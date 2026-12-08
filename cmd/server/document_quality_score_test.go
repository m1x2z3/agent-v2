package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

var (
	errQualityResults = errors.New("document quality: result contract is invalid")
	errQualityReview  = errors.New("document quality: review is incomplete or does not match results")
)

// 明细仅供本地人工复核，不能作为日志或提交摘要。三轮都必须列全，
// 未执行项显式记为 not_run，避免中途退出缩小指标分母。
type qualityResults struct {
	DatasetVersion   string          `json:"dataset_version"`
	Annotation       string          `json:"annotation"`
	Origin           string          `json:"origin"` // fake 或 real
	IntegrityChecked bool            `json:"integrity_checked"`
	Blockers         []string        `json:"blockers"`
	Rows             []qualityResult `json:"rows"`
}

type qualityRef struct {
	DocumentID string `json:"document_id"`
	VersionID  string `json:"version_id"`
	Sequence   int    `json:"sequence"`
}

type qualityEvidence struct {
	Ref     qualityRef `json:"ref"`
	Content string     `json:"content"`
}

type qualityUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type qualityResult struct {
	Round        int               `json:"round"`
	CaseID       string            `json:"case_id"`
	SearchStatus string            `json:"search_status"` // completed、failed、not_run
	SearchError  string            `json:"search_error"`
	Top5         []qualityRef      `json:"top5"`
	Outcome      string            `json:"outcome"` // answered、refused、failed、not_run
	Error        string            `json:"error"`
	Answer       string            `json:"answer"`
	Refusal      string            `json:"refusal"`
	Evidence     []qualityEvidence `json:"evidence"`
	Citations    []qualityRef      `json:"citations"`
	Usage        *qualityUsage     `json:"usage"` // nil 表示不可用，不冒充零消耗
}

type qualityReviews struct {
	ResultsSHA    string          `json:"results_sha"`
	OwnerApproved bool            `json:"owner_approved"`
	Rows          []qualityReview `json:"rows"`
}

type qualityReview struct {
	Round              int            `json:"round"`
	CaseID             string         `json:"case_id"`
	InventoryComplete  bool           `json:"inventory_complete"`
	RefusalCorrect     bool           `json:"refusal_correct"`
	Facts              []qualityClaim `json:"facts"`
	ExtraClaims        []qualityClaim `json:"extra_claims"`
	UnmatchedCitations []int          `json:"unmatched_citations"`
	Reason             string         `json:"reason"`
}

// 每个必答事实恰有一个记录；新增实质声明另列，不能把同义复述多次加分。
// Citations 是返回引用的零起始索引。平铺引用由人工映射到事实，
// Supported 是语义判断，不能用来源合法或字符串命中自动填成 true。
type qualityClaim struct {
	FactID    string           `json:"fact_id"`
	Statement string           `json:"statement"` // 新增事实的原声明，仅留本地复核
	Verdict   string           `json:"verdict"`   // correct、incorrect、missing
	Citations []qualitySupport `json:"citations"`
	Reason    string           `json:"reason"`
}

type qualitySupport struct {
	Index     int  `json:"index"`
	Supported bool `json:"supported"`
}

// 摘要采用独立白名单结构，不嵌入任何明细、人工理由或自由文本。
type qualityRatio struct {
	Numerator   float64 `json:"numerator"`
	Denominator int     `json:"denominator"`
}

func (r qualityRatio) value() float64 {
	if r.Denominator == 0 {
		return 0
	}
	return r.Numerator / float64(r.Denominator)
}

func (r qualityRatio) meets(threshold float64) bool {
	return r.Denominator > 0 && r.value()+1e-12 >= threshold
}

type qualityMetrics struct {
	Recall5        qualityRatio   `json:"recall_at_5"`
	Citations      qualityRatio   `json:"citation_accuracy"`
	Refusals       qualityRatio   `json:"refusal_accuracy"`
	FalseRefusals  qualityRatio   `json:"answerable_false_refusal"`
	CompleteAnswer qualityRatio   `json:"complete_answer"`
	AgentRecall3   qualityRatio   `json:"agent_recall_at_3"`
	Completion     qualityRatio   `json:"completion"`
	Errors         map[string]int `json:"errors"`
	SearchErrors   map[string]int `json:"search_errors"`
	UsageRows      int            `json:"usage_available_rows"`
	InputTokens    int            `json:"input_tokens"`
	OutputTokens   int            `json:"output_tokens"`
}

type qualityRange struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

type qualitySummary struct {
	ResultsSHA    string             `json:"results_sha"`
	Origin        string             `json:"origin"`
	Status        string             `json:"status"`
	Blockers      int                `json:"blockers"`
	Total         qualityMetrics     `json:"total"`
	Rounds        [3]qualityMetrics  `json:"rounds"`
	RecallRange   qualityRange       `json:"recall_range"`
	CitationRange qualityRange       `json:"citation_range"`
	RefusalRange  qualityRange       `json:"refusal_range"`
	Cases         []qualityCaseScore `json:"cases"`
}

type qualityCaseScore struct {
	Round          int          `json:"round"`
	CaseID         string       `json:"case_id"`
	Citations      qualityRatio `json:"citations"`
	CompleteAnswer bool         `json:"complete_answer"`
	CorrectRefusal bool         `json:"correct_refusal"`
}

func qualitySafeError(code string) bool {
	return slices.Contains([]string{"none", "not_run", "timeout", "provider", "embedding",
		"database", "transport", "invalid_response", "cancelled", "internal"}, code)
}

func qualityKnownRefs(data qualityDataset) map[qualityRef]string {
	refs := make(map[qualityRef]string)
	for _, doc := range data.Manifest.Documents {
		for _, chunk := range doc.Chunks {
			refs[qualityRef{doc.ID, doc.VersionID, chunk.Sequence}] =
				data.Sources[doc.ID][chunk.StartByte:chunk.EndByte]
		}
	}
	return refs
}

func qualityRowKey(round int, id string) string {
	return fmt.Sprintf("%d/%s", round, id)
}

// 先验证结构再计分。错误只返回固定分类，不夹带解码错误、正文或外部错误。
// 不认识的引用作为确定性阻断项保留，而不是从分母中删除。
func validateQualityResults(data qualityDataset, results qualityResults) (int, error) {
	if results.DatasetVersion != qualityDatasetVersion || results.Annotation != qualityAnnotation ||
		!slices.Contains([]string{"fake", "real"}, results.Origin) || len(results.Rows) != 90 {
		return 0, errQualityResults
	}
	blockers := len(results.Blockers)
	for _, code := range results.Blockers {
		if !slices.Contains([]string{"isolation", "citation_integrity", "snapshot", "redaction"}, code) {
			return 0, errQualityResults
		}
	}
	cases := make(map[string]bool)
	for _, c := range data.Cases {
		cases[c.ID] = true
	}
	known := qualityKnownRefs(data)
	seen := make(map[string]bool)
	for _, r := range results.Rows {
		key := qualityRowKey(r.Round, r.CaseID)
		if r.Round < 1 || r.Round > 3 || !cases[r.CaseID] || seen[key] ||
			!qualitySafeError(r.Error) || !qualitySafeError(r.SearchError) {
			return 0, errQualityResults
		}
		seen[key] = true
		switch r.SearchStatus {
		case "completed":
			if r.SearchError != "none" || len(r.Top5) > 5 {
				return 0, errQualityResults
			}
		case "failed", "not_run":
			if len(r.Top5) != 0 || r.SearchError == "none" ||
				(r.SearchStatus == "not_run") != (r.SearchError == "not_run") {
				return 0, errQualityResults
			}
		default:
			return 0, errQualityResults
		}
		switch r.Outcome {
		case "answered":
			if r.Error != "none" || !qualityText(r.Answer) || r.Refusal != "" {
				return 0, errQualityResults
			}
		case "refused":
			if r.Error != "none" || !qualityText(r.Answer) || len(r.Citations) != 0 ||
				!slices.Contains([]string{"no_results", "insufficient_evidence"}, r.Refusal) ||
				(r.Refusal == "no_results" && len(r.Evidence) != 0) {
				return 0, errQualityResults
			}
		case "failed", "not_run":
			if r.Error == "none" || (r.Outcome == "not_run") != (r.Error == "not_run") ||
				r.Answer != "" || r.Refusal != "" || len(r.Citations) != 0 ||
				(r.Outcome == "not_run" && (len(r.Evidence) != 0 || r.Usage != nil)) {
				return 0, errQualityResults
			}
		default:
			return 0, errQualityResults
		}
		if len(r.Evidence) > 3 || (r.Usage != nil && (r.Usage.InputTokens < 0 || r.Usage.OutputTokens < 0 ||
			r.Usage.InputTokens > 1_000_000_000 || r.Usage.OutputTokens > 1_000_000_000)) {
			return 0, errQualityResults
		}
		// 独立检索不能重复返回同一片段；证据正文必须与冻结版本完全一致。
		topSeen := make(map[qualityRef]bool)
		for _, ref := range r.Top5 {
			if _, ok := known[ref]; !ok || topSeen[ref] {
				blockers++
			}
			topSeen[ref] = true
		}
		evidence := make(map[qualityRef]bool)
		for _, e := range r.Evidence {
			content, ok := known[e.Ref]
			if !ok || content != e.Content || evidence[e.Ref] {
				blockers++
			}
			evidence[e.Ref] = ok && content == e.Content
		}
		cited := make(map[qualityRef]bool)
		for _, ref := range r.Citations {
			if !evidence[ref] || cited[ref] {
				blockers++
			}
			cited[ref] = true
		}
	}
	return blockers, nil
}

func qualityRecall(refs []qualityRef, relevant []string, known map[qualityRef]string) float64 {
	if len(relevant) == 0 {
		return 0
	}
	hits := make(map[string]bool)
	for _, ref := range refs {
		if _, ok := known[ref]; ok {
			key := fmt.Sprintf("%s:%d", ref.DocumentID, ref.Sequence)
			if slices.Contains(relevant, key) {
				hits[key] = true
			}
		}
	}
	return float64(len(hits)) / float64(len(relevant))
}

// 基础项始终存在；多个引用中只选一个作为基础支持，其余逐项计分。
// 每个返回引用都必须被人工映射；同一事实内重复映射同一索引拒绝评分。
func scoreQualityClaims(c qualityCase, r qualityResult, review qualityReview, known map[qualityRef]string) (qualityRatio, bool, error) {
	var score qualityRatio
	if !review.InventoryComplete || !qualityText(review.Reason) || len(review.Facts) != len(c.RequiredFacts) {
		return score, false, errQualityReview
	}
	facts := make(map[string]bool)
	for _, fact := range c.RequiredFacts {
		facts[fact.ID] = true
	}
	seenFacts := make(map[string]bool)
	seenStatements := make(map[string]bool)
	mapped := make(map[int]bool)
	complete := r.Outcome == "answered"
	claims := append(slices.Clone(review.Facts), review.ExtraClaims...)
	for i, claim := range claims {
		required := i < len(review.Facts)
		statement := strings.TrimSpace(claim.Statement)
		if (required && (!facts[claim.FactID] || seenFacts[claim.FactID])) ||
			(!required && (claim.FactID != "" || claim.Verdict == "missing" ||
				!qualityText(statement) || seenStatements[statement])) ||
			!slices.Contains([]string{"correct", "incorrect", "missing"}, claim.Verdict) ||
			!qualityText(claim.Reason) ||
			((r.Outcome == "failed" || r.Outcome == "not_run" || (required && r.Outcome == "refused")) &&
				(claim.Verdict != "missing" || len(claim.Citations) != 0)) ||
			(claim.Verdict == "missing" && len(claim.Citations) != 0) {
			return qualityRatio{}, false, errQualityReview
		}
		seenFacts[claim.FactID] = true
		seenStatements[statement] = true
		score.Denominator++
		supported := 0
		seenLinks := make(map[int]bool)
		for _, link := range claim.Citations {
			if link.Index < 0 || link.Index >= len(r.Citations) || seenLinks[link.Index] {
				return qualityRatio{}, false, errQualityReview
			}
			seenLinks[link.Index], mapped[link.Index] = true, true
			ref := r.Citations[link.Index]
			valid := false
			for _, e := range r.Evidence {
				content, exists := known[ref]
				if e.Ref == ref && exists && e.Content == content {
					valid = true
				}
			}
			// 相同三元组的后续重复引用不能增加正确分子。
			duplicate := slices.Contains(r.Citations[:link.Index], ref)
			if claim.Verdict == "correct" && link.Supported && valid && !duplicate {
				supported++
			}
		}
		if len(claim.Citations) > 1 {
			score.Denominator += len(claim.Citations) - 1
		}
		score.Numerator += float64(supported)
		complete = complete && claim.Verdict == "correct" && supported > 0 &&
			supported == len(claim.Citations)
	}
	// 无法对应任何事实的返回引用也必须显式评审并计失败；没有填写不等于无效，
	// 而是漏评。与已映射事实重复登记则会重复扣分，因此拒绝。
	for _, index := range review.UnmatchedCitations {
		if index < 0 || index >= len(r.Citations) || mapped[index] {
			return qualityRatio{}, false, errQualityReview
		}
		mapped[index] = true
		score.Denominator++
		complete = false
	}
	if len(mapped) != len(r.Citations) {
		return qualityRatio{}, false, errQualityReview
	}
	return score, complete, nil
}

func scoreDocumentQuality(data qualityDataset, raw []byte, reviews qualityReviews) (qualitySummary, error) {
	var results qualityResults
	if err := validateDocumentQualityDataset(data); err != nil {
		return qualitySummary{}, err
	}
	if decodeQualityJSON(raw, &results) != nil {
		return qualitySummary{}, errQualityResults
	}
	blockers, err := validateQualityResults(data, results)
	if err != nil {
		return qualitySummary{}, err
	}
	if reviews.ResultsSHA != qualitySHA(raw) || len(reviews.Rows) != 90 {
		return qualitySummary{}, errQualityReview
	}
	reviewMap := make(map[string]qualityReview)
	for _, review := range reviews.Rows {
		key := qualityRowKey(review.Round, review.CaseID)
		if _, exists := reviewMap[key]; exists {
			return qualitySummary{}, errQualityReview
		}
		reviewMap[key] = review
	}
	cases := make(map[string]qualityCase)
	for _, c := range data.Cases {
		cases[c.ID] = c
	}
	known := qualityKnownRefs(data)
	summary := qualitySummary{ResultsSHA: qualitySHA(raw), Origin: results.Origin, Blockers: blockers}
	for _, r := range results.Rows {
		review, exists := reviewMap[qualityRowKey(r.Round, r.CaseID)]
		if !exists || (review.RefusalCorrect && (r.Outcome != "refused" || len(cases[r.CaseID].RequiredFacts) != 0)) {
			return qualitySummary{}, errQualityReview
		}
		c := cases[r.CaseID]
		citations, complete, err := scoreQualityClaims(c, r, review, known)
		if err != nil {
			return qualitySummary{}, err
		}
		// refused 状态仍可能夹带编造的事实；不能仅凭状态或人工总标签给拒答加分。
		if review.RefusalCorrect && citations.Numerator != float64(citations.Denominator) {
			return qualitySummary{}, errQualityReview
		}
		summary.Cases = append(summary.Cases, qualityCaseScore{
			Round: r.Round, CaseID: r.CaseID, Citations: citations,
			CompleteAnswer: len(c.RequiredFacts) > 0 && complete, CorrectRefusal: review.RefusalCorrect,
		})
		// 同一个样本同时累积到全量和所在轮；固定题集保证 60/30/90 分母不变。
		for _, m := range []*qualityMetrics{&summary.Total, &summary.Rounds[r.Round-1]} {
			if m.Errors == nil {
				m.Errors, m.SearchErrors = make(map[string]int), make(map[string]int)
			}
			m.Completion.Denominator++
			if r.Outcome == "answered" || r.Outcome == "refused" {
				m.Completion.Numerator++
			} else {
				m.Errors[r.Error]++
			}
			if r.SearchStatus != "completed" {
				m.SearchErrors[r.SearchError]++
			}
			m.Citations.Numerator += citations.Numerator
			m.Citations.Denominator += citations.Denominator
			if len(c.RequiredFacts) > 0 {
				m.Recall5.Denominator++
				m.Recall5.Numerator += qualityRecall(r.Top5, c.RelevantChunks, known)
				m.AgentRecall3.Denominator++
				var refs []qualityRef
				for _, e := range r.Evidence {
					if content, ok := known[e.Ref]; ok && content == e.Content {
						refs = append(refs, e.Ref)
					}
				}
				m.AgentRecall3.Numerator += qualityRecall(refs, c.RelevantChunks, known)
				m.FalseRefusals.Denominator++
				if r.Outcome == "refused" {
					m.FalseRefusals.Numerator++
				}
				m.CompleteAnswer.Denominator++
				if complete {
					m.CompleteAnswer.Numerator++
				}
			} else {
				m.Refusals.Denominator++
				if review.RefusalCorrect {
					m.Refusals.Numerator++
				}
			}
			if r.Usage != nil {
				m.UsageRows++
				m.InputTokens += r.Usage.InputTokens
				m.OutputTokens += r.Usage.OutputTokens
			}
		}
	}
	summary.RecallRange = qualityRoundRange(summary.Rounds, func(m qualityMetrics) qualityRatio { return m.Recall5 })
	summary.CitationRange = qualityRoundRange(summary.Rounds, func(m qualityMetrics) qualityRatio { return m.Citations })
	summary.RefusalRange = qualityRoundRange(summary.Rounds, func(m qualityMetrics) qualityRatio { return m.Refusals })
	// Fake 可验证计算，但绝不能产出真实质量通过；Owner 确认与完整性验收独立设门。
	switch {
	case blockers > 0:
		summary.Status = "blocked"
	case results.Origin == "fake":
		summary.Status = "simulation"
	case !reviews.OwnerApproved || !results.IntegrityChecked:
		summary.Status = "pending"
	case summary.Total.Recall5.meets(.85) && summary.Total.Citations.meets(.90) && summary.Total.Refusals.meets(.90):
		summary.Status = "passed"
	default:
		summary.Status = "failed"
	}
	return summary, nil
}

func qualityRoundRange(rounds [3]qualityMetrics, metric func(qualityMetrics) qualityRatio) qualityRange {
	r := qualityRange{Min: 1}
	for _, round := range rounds {
		value := metric(round).value()
		r.Min, r.Max = math.Min(r.Min, value), math.Max(r.Max, value)
	}
	return r
}

func encodeQualitySummary(summary qualitySummary) ([]byte, error) {
	return json.MarshalIndent(summary, "", "  ")
}
