package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"agent-v2/internal/agent"
	"agent-v2/internal/llm"
)

// /agent 与 Run 执行共用的稳定错误码。
const (
	codeModelNotConfigured = "MODEL_NOT_CONFIGURED"
	codeRateLimited        = "LLM_RATE_LIMITED"
	codeAgentFailed        = "AGENT_FAILED"
)

// maxQuestionRunes 是 question 去空白后的最大字符数。
const maxQuestionRunes = 4000

// ---------------------------------------------------------------------------
// 请求与响应 DTO
// ---------------------------------------------------------------------------

// agentRequest 是 POST /agent 的请求体。
type agentRequest struct {
	Question string `json:"question"`
}

// toolCall 是响应里的单条工具轨迹，字段名与 agent.ToolCall 对齐。
type toolCall struct {
	ToolName  string          `json:"tool_name"`
	Arguments json.RawMessage `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

// agentResponse 是 POST /agent 的成功响应体。
type agentResponse struct {
	RequestID string     `json:"request_id"`
	RunID     string     `json:"run_id"`
	Answer    string     `json:"answer"`
	ToolCalls []toolCall `json:"tool_calls"`
}

// ---------------------------------------------------------------------------
// 请求编排
// ---------------------------------------------------------------------------

// serveAgent 处理 POST /agent。
//
// 处理顺序固定为：request ID → 方法 → Content-Type → 请求体与 Question 校验
// → 模型是否配置 → run ID → 调用 Agent。这样同一个非法请求不会因为是否配置
// 模型而得到不同结果。
func (h *Handler) serveAgent(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.beginJSONRequest(w, r, requestOptions{timeout: h.config.AgentRequestTimeout, msg: "agent request"})
	defer scope.finish()
	if !ok {
		return
	}

	w = scope.recorder
	state := scope.state
	requestID := scope.requestID
	ctx := scope.ctx

	// MaxBytesReader 通过内部接口在写入方上做 requestTooLarge 标记，
	// 必须传原始 ResponseWriter；recorder 会遮住该标记，导致服务端不知道
	// 请求体超限、无法按原生方式关闭连接。
	question, bodyConsumed, problem := decodeAgentQuestion(ctx, scope.recorder.ResponseWriter, r)
	if problem != nil {
		if !bodyConsumed {
			closeUnreadBody(w, r)
		}
		state.code = problem.code
		if problem.status == 0 {
			// 读取期间客户端断开：没有响应接收方，不写虚构状态码。
			return
		}
		writeError(w, problem.status, requestID, "", problem.code, problem.message)
		return
	}

	if h.agent == nil {
		state.code = codeModelNotConfigured
		writeError(w, http.StatusServiceUnavailable, requestID, "", codeModelNotConfigured, "model is not configured")
		return
	}

	runID, err := h.newRunID()
	if err != nil {
		state.code = codeInternalError
		writeError(w, http.StatusInternalServerError, requestID, "", codeInternalError, "could not generate run id")
		return
	}
	state.runID = runID

	result, err := h.agent.Run(ctx, question)
	if err != nil {
		state.err = err

		status, code, message := classifyAgentError(ctx, err)
		state.code = code
		if status == 0 {
			// 客户端已断开或主动取消：没有响应接收方，不写虚构状态码。
			return
		}
		writeError(w, status, requestID, runID, code, message)
		return
	}

	state.toolCalls = len(result.ToolCalls)
	state.counted = true

	writeJSON(w, http.StatusOK, agentResponse{
		RequestID: requestID,
		RunID:     runID,
		Answer:    result.Answer.Answer,
		ToolCalls: toToolCalls(result.ToolCalls),
	})
}

// ---------------------------------------------------------------------------
// 请求校验
// ---------------------------------------------------------------------------

// decodeAgentQuestion 有界、严格地解析请求体并校验 Question。
//
// ctx 是本请求的总预算：读取期间客户端断开映射为「不写响应」，预算到期映射为
// 504，两者都不应该变成 400。
func decodeAgentQuestion(ctx context.Context, w http.ResponseWriter, r *http.Request) (string, bool, *requestProblem) {
	var payload agentRequest
	consumed, problem := readStrictJSONObject(ctx, w, r, &payload)
	if problem != nil {
		return "", consumed, problem
	}

	question := strings.TrimSpace(payload.Question)
	if question == "" {
		return "", true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question must not be empty"}
	}
	if utf8.RuneCountInString(question) > maxQuestionRunes {
		return "", true, &requestProblem{status: http.StatusBadRequest, code: codeInvalidRequest, message: "question is too long"}
	}

	return question, true, nil
}

// ---------------------------------------------------------------------------
// 错误映射
// ---------------------------------------------------------------------------

// classifyAgentError 把 Agent 错误映射成稳定的 (HTTP 状态, code, message)。
//
// status 为 0 表示客户端已取消、不应写响应。
//
// 必须传入本次请求的 Context：工具自身有 2 秒预算，它的 DeadlineExceeded 只代表
// 工具失败，不代表整请求超时。只有请求 Context 自己到期才映射 504。
// agentFailure 是 /agent 与 runs 共享的失败分类结果。
//
// Status 为 0 表示客户端已取消：不写响应，只记录日志。
type agentFailure struct {
	Status  int
	Code    string
	Message string
	Stage   string
	Op      string
}

// classifyAgentFailure 把 Agent 错误映射为稳定的 HTTP 状态、code 与 Stage/Op。
//
// 请求级结束优先：客户端取消不写响应，请求预算到期才是整请求 504。
func classifyAgentFailure(ctx context.Context, err error) agentFailure {
	failure := agentFailure{
		Status:  http.StatusBadGateway,
		Code:    codeAgentFailed,
		Message: "agent request failed",
	}

	var stageErr *agent.StageError
	if errors.As(err, &stageErr) {
		failure.Stage = string(stageErr.Stage)
		failure.Op = stageErr.Op
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.Canceled) {
			return agentFailure{
				Status: 0,
				Code:   codeRequestCanceled,
				Stage:  failure.Stage,
				Op:     failure.Op,
			}
		}
		return agentFailure{
			Status:  http.StatusGatewayTimeout,
			Code:    codeRequestTimeout,
			Message: "the request timed out",
			Stage:   failure.Stage,
			Op:      failure.Op,
		}
	}

	if errors.Is(err, context.Canceled) {
		return agentFailure{
			Status: 0,
			Code:   codeRequestCanceled,
			Stage:  failure.Stage,
			Op:     failure.Op,
		}
	}

	var llmErr *llm.Error
	if errors.As(err, &llmErr) {
		switch llmErr.Code {
		case llm.CodeCanceled:
			return agentFailure{
				Status: 0,
				Code:   codeRequestCanceled,
				Stage:  failure.Stage,
				Op:     failure.Op,
			}
		case llm.CodeTimeout:
			return agentFailure{
				Status:  http.StatusGatewayTimeout,
				Code:    codeRequestTimeout,
				Message: "the model request timed out",
				Stage:   failure.Stage,
				Op:      failure.Op,
			}
		case llm.CodeRateLimited:
			return agentFailure{
				Status:  http.StatusTooManyRequests,
				Code:    codeRateLimited,
				Message: "the model rate limited the request",
				Stage:   failure.Stage,
				Op:      failure.Op,
			}
		}
	}

	return failure
}

// classifyAgentError 保留原有签名，供 /agent 使用。
func classifyAgentError(ctx context.Context, err error) (int, string, string) {
	failure := classifyAgentFailure(ctx, err)
	return failure.Status, failure.Code, failure.Message
}

// toToolCalls 把 Agent 的工具轨迹映射成响应 DTO；没有工具时返回空切片而不是 nil，
// 保证 JSON 里是 []。
func toToolCalls(calls []agent.ToolCall) []toolCall {
	converted := make([]toolCall, 0, len(calls))
	for _, call := range calls {
		converted = append(converted, toolCall{
			ToolName:  call.ToolName,
			Arguments: call.Arguments,
			Output:    call.Output,
		})
	}
	return converted
}
