package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"

	"agent-v2/internal/agent"
	"agent-v2/internal/document"
	"agent-v2/internal/embedding"
	"agent-v2/internal/jsonstrict"
	"agent-v2/internal/tool"

	"github.com/jackc/pgx/v5/pgconn"
)

var errQualityCollection = errors.New("document quality: collection contains execution or integrity failures")

type qualityHTTPError string

func (e qualityHTTPError) Error() string { return "document quality: " + string(e) }

// 采集只使用原有 Searcher 与真实 HTTP 入口，不直接调用 Agent 或自己写入 Run。
// 初始化全量未执行项并先保存，保证取消时仍然有完整的固定分母。
func collectDocumentQuality(ctx context.Context, data qualityDataset, searcher *document.Searcher, api *restartAPI, root *os.Root, origin string) (qualityResults, error) {
	if err := validateDocumentQualityDataset(data); err != nil {
		return qualityResults{}, err
	}
	if origin != "fake" && origin != "real" {
		return qualityResults{}, errQualityResults
	}
	results := newQualityResults(data, origin)
	if err := saveQualityResults(root, results); err != nil {
		return results, err
	}
	failed := false
	conversations, keys := make(map[string]bool), make(map[string]bool)
	for i := range results.Rows {
		if ctx.Err() != nil {
			failed = true
			break
		}
		row, c := &results.Rows[i], data.Cases[i%len(data.Cases)]
		// Top-5 永远用原题；Agent 自己生成的查询只存在于其工具调用中。
		hits, err := searcher.Search(ctx, "local", c.Question, 5)
		if err != nil {
			row.SearchStatus, row.SearchError, failed = "failed", qualitySearchError(err), true
		} else {
			row.SearchStatus, row.SearchError = "completed", "none"
			for _, hit := range hits {
				row.Top5 = append(row.Top5, qualityRef{hit.DocumentID, hit.VersionID, hit.Sequence})
				if !qualityValidHit(data, tool.DocumentHit{
					DocumentID: hit.DocumentID, VersionID: hit.VersionID, Sequence: hit.Sequence,
					HeadingPath: hit.HeadingPath, StartByte: hit.StartByte, EndByte: hit.EndByte,
					StartLine: hit.StartLine, EndLine: hit.EndLine, Content: hit.Content,
				}) {
					results.Blockers = append(results.Blockers, "citation_integrity")
					failed = true
				}
			}
		}
		if ctx.Err() == nil {
			if err := collectQualityRun(ctx, data, api, c, row, conversations, keys); err != nil {
				failed = true
				var failure qualityHTTPError
				if errors.As(err, &failure) && failure == "snapshot" {
					results.Blockers = append(results.Blockers, "snapshot")
				}
			}
		} else {
			failed = true
		}
		// 每题都检查点保存；单题失败继续下一题，文件写失败则立即停下。
		if err := saveQualityResults(root, results); err != nil {
			return results, err
		}
	}
	blockers, err := validateQualityResults(data, results)
	if err != nil || blockers > 0 {
		failed = true
	}
	// 日志、数据库隔离和外部调用数由验收入口核验后再设 IntegrityChecked。
	// 采集函数本身不能凭 HTTP 成功替代这些检查。
	if failed {
		return results, errQualityCollection
	}
	return results, nil
}

func newQualityResults(data qualityDataset, origin string) qualityResults {
	results := qualityResults{DatasetVersion: qualityDatasetVersion, Annotation: qualityAnnotation, Origin: origin}
	for round := 1; round <= 3; round++ {
		for _, c := range data.Cases {
			results.Rows = append(results.Rows, qualityResult{
				Round: round, CaseID: c.ID, SearchStatus: "not_run", SearchError: "not_run",
				Outcome: "not_run", Error: "not_run",
			})
		}
	}
	return results
}

func qualitySearchError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	var embedErr *embedding.Error
	if errors.As(err, &embedErr) {
		switch embedErr.Code {
		case embedding.CodeTimeout:
			return "timeout"
		case embedding.CodeCanceled:
			return "cancelled"
		}
		return "embedding"
	}
	var pgErr *pgconn.PgError
	var connectErr *pgconn.ConnectError
	if errors.As(err, &pgErr) || errors.As(err, &connectErr) {
		return "database"
	}
	// 无法从受控类型识别的故障只记内部错误，不能根据自由文本猜测数据库故障。
	return "internal"
}

// 本阶段只需安全分类，原始 HTTP 错误和响应正文不能进入错误文本。
func qualityTransportError(err error) error {
	if errors.Is(err, context.Canceled) {
		return qualityHTTPError("cancelled")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return qualityHTTPError("timeout")
	}
	return qualityHTTPError("transport")
}

func qualityHTTP(ctx context.Context, api *restartAPI, method, path, key string, payload any) (int, map[string]any, error) {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, qualityHTTPError("internal")
		}
		body = bytes.NewReader(raw)
	}
	request, err := http.NewRequestWithContext(ctx, method, api.url+path, body)
	if err != nil {
		return 0, nil, qualityHTTPError("internal")
	}
	request.Header.Set("Content-Type", "application/json")
	if api.token != "" {
		request.Header.Set("Authorization", "Bearer "+api.token)
	}
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	response, err := api.client.Do(request)
	if err != nil {
		return 0, nil, qualityTransportError(err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil {
		return 0, nil, qualityHTTPError("transport")
	}
	if len(raw) > 1<<20 || jsonstrict.Check(raw) != nil {
		return 0, nil, qualityHTTPError("invalid_response")
	}
	var result map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&result) != nil || result == nil {
		return 0, nil, qualityHTTPError("invalid_response")
	}
	id, _ := result["request_id"].(string)
	if id == "" || id != response.Header.Get("X-Request-ID") || api.seen[id] ||
		(method == http.MethodGet && response.Header.Get("Cache-Control") != "no-store") {
		return 0, nil, qualityHTTPError("invalid_response")
	}
	api.seen[id] = true
	return response.StatusCode, result, nil
}

func qualityAPIError(response map[string]any) string {
	code, _ := response["error_code"].(string)
	if envelope, ok := response["error"].(map[string]any); ok {
		code, _ = envelope["code"].(string)
	}
	switch code {
	case "LLM_RATE_LIMITED", "LLM_AUTH", "LLM_UPSTREAM", "MODEL_NOT_CONFIGURED":
		return "provider"
	case "REQUEST_TIMEOUT", "LLM_TIMEOUT":
		return "timeout"
	case "LLM_CANCELED":
		return "cancelled"
	case "LLM_TRANSPORT":
		return "transport"
	case "LLM_INVALID_RESPONSE":
		return "invalid_response"
	case "AGENT_FAILED":
		if response["error_op"] == "decode" || response["error_op"] == "validate" {
			return "invalid_response"
		}
		// HTTP 有意隐藏工具底层原因；不得把所有 tool.execute 故障猜成 Embedding。
		return "internal"
	default:
		return "internal"
	}
}

func collectQualityRun(ctx context.Context, data qualityDataset, api *restartAPI, c qualityCase, row *qualityResult, conversations, keys map[string]bool) (err error) {
	row.Outcome, row.Error = "failed", "internal"
	defer func() {
		var failure qualityHTTPError
		if row.Outcome == "failed" && errors.As(err, &failure) && qualitySafeError(string(failure)) {
			row.Error = string(failure)
		}
	}()
	status, conversation, err := qualityHTTP(ctx, api, http.MethodPost, "/conversations", "",
		map[string]string{"title": "document-quality"})
	if err != nil {
		return err
	}
	id, _ := conversation["id"].(string)
	if status != 201 || id == "" || strings.ContainsAny(id, "/?#") || conversations[id] {
		return qualityHTTPError("invalid_response")
	}
	conversations[id] = true
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return qualityHTTPError("internal")
	}
	key := hex.EncodeToString(random)
	if keys[key] {
		return qualityHTTPError("internal")
	}
	keys[key] = true
	status, response, err := qualityHTTP(ctx, api, http.MethodPost, "/conversations/"+id+"/runs", key,
		map[string]string{"question": c.Question, "mode": "documents"})
	if err != nil {
		return err
	}
	runID, _ := response["run_id"].(string)
	if runID == "" || strings.ContainsAny(runID, "/?#") {
		row.Error = qualityAPIError(response)
		return errQualityCollection
	}
	if status == 201 {
		if response["conversation_id"] != id || response["created"] != true {
			return qualityHTTPError("invalid_response")
		}
		if err := qualityParseRun(data, response, row); err != nil {
			return err
		}
	} else {
		row.Error = qualityAPIError(response)
	}
	// 无论成功还是失败都读回持久化终态；GET 不得触发新模型调用。
	getStatus, snapshot, err := qualityHTTP(ctx, api, http.MethodGet, "/runs/"+runID, "", nil)
	if err != nil {
		return qualityHTTPError("snapshot")
	}
	if getStatus != 200 || snapshot["run_id"] != runID || snapshot["conversation_id"] != id ||
		snapshot["mode"] != "documents" {
		return qualityHTTPError("snapshot")
	}
	if status == 201 {
		expected := withoutRestartRequestID(response)
		expected["created"] = false
		if !reflect.DeepEqual(expected, withoutRestartRequestID(snapshot)) {
			return qualityHTTPError("snapshot")
		}
		return nil
	}
	failure, ok := response["error"].(map[string]any)
	if !ok || snapshot["status"] != "failed" || snapshot["error_code"] != failure["code"] {
		return qualityHTTPError("snapshot")
	}
	for _, field := range []string{"answer", "document_answer", "token_usage", "analysis_summary", "assistant_message_id"} {
		if _, present := snapshot[field]; present {
			return qualityHTTPError("snapshot")
		}
	}
	calls, ok := snapshot["tool_calls"].([]any)
	if !ok || len(calls) != 0 {
		return qualityHTTPError("snapshot")
	}
	row.Error = qualityAPIError(snapshot)
	return errQualityCollection
}

// 转换时仅取评分需要的字段；不保存模型 Prompt、摘要或原始供应商报文。
// 成功结果先完整验证，再一次性赋值，避免畸形响应留下半份“成功”答案。
func qualityParseRun(data qualityDataset, response map[string]any, row *qualityResult) error {
	raw, err := json.Marshal(response)
	if err != nil {
		return qualityHTTPError("invalid_response")
	}
	var wire struct {
		Status         string                `json:"status"`
		Mode           string                `json:"mode"`
		Answer         string                `json:"answer"`
		DocumentAnswer *agent.DocumentAnswer `json:"document_answer"`
		ToolCalls      []struct {
			Name      string            `json:"tool_name"`
			Arguments json.RawMessage   `json:"arguments"`
			Output    tool.SearchOutput `json:"output"`
		} `json:"tool_calls"`
		Usage *struct {
			Input  int `json:"prompt_tokens"`
			Output int `json:"completion_tokens"`
			Total  int `json:"total_tokens"`
		} `json:"token_usage"`
	}
	if json.Unmarshal(raw, &wire) != nil || wire.Status != "succeeded" || wire.Mode != "documents" ||
		!qualityText(wire.Answer) || wire.DocumentAnswer == nil || len(wire.ToolCalls) != 1 ||
		wire.ToolCalls[0].Name != "search_project_docs" || wire.ToolCalls[0].Output.Documents == nil {
		return qualityHTTPError("invalid_response")
	}
	var args struct {
		Query string `json:"query"`
	}
	if decodeQualityJSON(wire.ToolCalls[0].Arguments, &args) != nil {
		return qualityHTTPError("invalid_response")
	}
	if normalized, err := document.NormalizeSearchQuery(args.Query); err != nil || normalized != args.Query {
		return qualityHTTPError("invalid_response")
	}
	copy := *row
	copy.Outcome, copy.Error, copy.Answer = wire.DocumentAnswer.Status, "none", wire.Answer
	copy.Refusal = wire.DocumentAnswer.Reason
	evidenceSeen, citationSeen := make(map[qualityRef]bool), make(map[qualityRef]bool)
	if len(wire.ToolCalls[0].Output.Documents) > 3 || len(wire.DocumentAnswer.Citations) > 3 {
		return qualityHTTPError("invalid_response")
	}
	for _, hit := range wire.ToolCalls[0].Output.Documents {
		ref := qualityRef{hit.DocumentID, hit.VersionID, hit.Sequence}
		if !qualityValidHit(data, hit) || evidenceSeen[ref] {
			return qualityHTTPError("snapshot")
		}
		evidenceSeen[ref] = true
		copy.Evidence = append(copy.Evidence, qualityEvidence{
			Ref: qualityRef{hit.DocumentID, hit.VersionID, hit.Sequence}, Content: hit.Content,
		})
	}
	for _, citation := range wire.DocumentAnswer.Citations {
		ref := qualityRef{citation.DocumentID, citation.VersionID, citation.Sequence}
		if citationSeen[ref] {
			return qualityHTTPError("snapshot")
		}
		citationSeen[ref] = true
		found := false
		for _, hit := range wire.ToolCalls[0].Output.Documents {
			if citation.DocumentID == hit.DocumentID && citation.VersionID == hit.VersionID && citation.Sequence == hit.Sequence {
				found = reflect.DeepEqual(citation.HeadingPath, hit.HeadingPath) &&
					citation.StartByte == hit.StartByte && citation.EndByte == hit.EndByte &&
					citation.StartLine == hit.StartLine && citation.EndLine == hit.EndLine
			}
		}
		if !found {
			return qualityHTTPError("snapshot")
		}
		copy.Citations = append(copy.Citations, qualityRef{citation.DocumentID, citation.VersionID, citation.Sequence})
	}
	if wire.Usage != nil {
		if wire.Usage.Input < 0 || wire.Usage.Output < 0 || wire.Usage.Total != wire.Usage.Input+wire.Usage.Output {
			return qualityHTTPError("invalid_response")
		}
		copy.Usage = &qualityUsage{wire.Usage.Input, wire.Usage.Output}
	}
	switch copy.Outcome {
	case "answered":
		if copy.Refusal != "" || len(copy.Citations) == 0 {
			return qualityHTTPError("invalid_response")
		}
	case "refused":
		if len(copy.Citations) != 0 ||
			(copy.Refusal != "no_results" && copy.Refusal != "insufficient_evidence") ||
			(copy.Refusal == "no_results" && len(copy.Evidence) != 0) ||
			(copy.Refusal == "insufficient_evidence" && len(copy.Evidence) == 0) {
			return qualityHTTPError("invalid_response")
		}
	default:
		return qualityHTTPError("invalid_response")
	}
	*row = copy
	return nil
}

func qualityValidHit(data qualityDataset, hit tool.DocumentHit) bool {
	for _, doc := range data.Manifest.Documents {
		if doc.ID != hit.DocumentID || doc.VersionID != hit.VersionID {
			continue
		}
		for _, chunk := range doc.Chunks {
			if chunk.Sequence == hit.Sequence {
				return reflect.DeepEqual(chunk.HeadingPath, hit.HeadingPath) &&
					chunk.StartByte == hit.StartByte && chunk.EndByte == hit.EndByte &&
					chunk.StartLine == hit.StartLine && chunk.EndLine == hit.EndLine &&
					data.Sources[doc.ID][chunk.StartByte:chunk.EndByte] == hit.Content
			}
		}
	}
	return false
}
