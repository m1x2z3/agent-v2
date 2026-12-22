// Package httpapi 提供本服务的 HTTP 入口与已有业务处理组件。
//
// 当前生产使用 NewAuthenticationHandler，开放健康检查、登录和当前身份；原 Handler 保留业务组件回归，
// 不能直接装配到生产以绕过尚未完成的身份与隔离检查。
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/queue"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

// 路由层稳定错误码。客户端按 code 分支处理，message 只用于人阅读。
//
// 请求处理共用错误码定义在 request.go，业务错误码保留在对应处理文件中。
const (
	codeNotFound               = "NOT_FOUND"
	codeMethodNotAllowed       = "METHOD_NOT_ALLOWED"
	codeAsyncNotReady          = "ASYNC_NOT_READY"
	codeAsyncRunNotCancellable = "ASYNC_RUN_NOT_CANCELLABLE"
)

// 路由路径，精确匹配："/agent/" 与 "/agent/x" 都属于未注册路径。
const (
	healthPath        = "/health"
	loginPath         = "/auth/login"
	identityPath      = "/auth/me"
	agentPath         = "/agent"
	conversationsPath = "/conversations"
	runsPath          = "/runs"

	teamMembersPath       = "/team/members"
	teamMemberSetRolePath = "/team/members/set-role"
	teamMemberRemovePath  = "/team/members/remove"
	approvalsPath         = "/approvals"

	// messagesSuffix 是追加消息路径的固定后缀。
	messagesSuffix = "/messages"
)

// routeKind 只描述已经存在的路径，让业务分发与生产门禁共用同一份识别规则。
type routeKind uint8

const (
	routeUnknown routeKind = iota
	routeHealth
	routeLogin
	routeIdentity
	routeAgent
	routeConversations
	routeConversation
	routeMessages
	routeRuns
	routeRun
	routeRunCancel
	routeRunReconcile
	routeTeamMembers
	routeTeamMemberSetRole
	routeTeamMemberRemove
	routeApprovals
	routeApproval
	routeApprovalApprove
	routeApprovalReject
)

// 会话子资源名。只允许这两个固定值，避免把任意路径当成资源。
const (
	conversationMessagesResource = "messages"
	conversationRunsResource     = "runs"
)

// healthResponse 是 GET /health 的响应体。
type healthResponse struct {
	Status string `json:"status"`
}

// errorResponse 是统一的错误响应体。
//
// request_id / run_id 仅在对应处理流程已生成或取得时出现；
// 健康检查与未匹配路由不附带这些字段。
type errorResponse struct {
	RequestID string      `json:"request_id,omitempty"`
	RunID     string      `json:"run_id,omitempty"`
	Error     errorDetail `json:"error"`
}

// errorDetail 只包含稳定错误码和可读信息，不暴露内部堆栈或上游响应。
type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// persistenceStore 是 HTTP 层需要的最小持久化能力。
//
// 只包含当前路由真实调用的方法，不是通用 DB interface；
// *store.Store 在生产中满足它，HTTP 单测使用确定性 Fake。
type persistenceStore interface {
	CreateConversation(context.Context, store.CreateConversationParams) (store.Conversation, error)
	AppendMessage(context.Context, store.AppendMessageParams) (store.Message, error)
	StartRun(context.Context, store.StartRunParams) (store.Run, bool, error)
	FinishRun(context.Context, store.FinishRunParams) (store.Run, error)
	FailRun(context.Context, store.FailRunParams) (store.Run, error)
	GetRunResult(context.Context, string, string, string) (store.RunResult, error)
	ReconcileIssueRun(context.Context, string, string, string) (store.ReconcileIssueRunResult, error)
	GetConversation(context.Context, string, string, string) (store.Conversation, error)
	ListMessages(context.Context, store.ListMessagesParams) (store.MessagePage, error)
	ListRuns(context.Context, store.ListRunsParams) ([]store.RunSummary, error)
}

// asyncRunStore 是异步 HTTP 提交需要的最小 Store 能力。
//
// 它独立于同步 persistenceStore，避免为了一个可选入口扩展所有历史 Fake 的契约。
type asyncRunStore interface {
	StartAsyncRun(context.Context, store.StartAsyncRunParams) (store.Run, bool, error)
}

// asyncCancelStore 是取消接口需要的最小 Store 能力。
type asyncCancelStore interface {
	CancelAsyncRun(context.Context, store.CancelAsyncRunParams) (store.Run, error)
}

// AsyncPublisher 是 HTTP 层需要的最小异步投递边界。
//
// 具体 Redis Stream 和发布幂等由 queue.Publisher 负责，HTTP 层只依赖稳定的调用契约。
type AsyncPublisher interface {
	PublishAsyncRun(context.Context, queue.PublishAsyncRunParams) (queue.PublishAsyncRunResult, error)
}

// AsyncProfileProvider 提供服务端计算的异步执行 profile 摘要。
//
// HTTP 不接收调用方传入的 profile；后续异步提交和 Worker 都使用同一服务端实现。
type AsyncProfileProvider interface {
	ProfileHash(store.RunMode) (string, error)
}

// HandlerConfig 收敛持续增长的运行参数。
type HandlerConfig struct {
	// AgentRequestTimeout 是 POST /agent 的整请求上限。
	AgentRequestTimeout time.Duration
	// PersistenceTimeout 是会话/消息/Run 读写接口的整请求上限。
	PersistenceTimeout time.Duration
	// RunModel 是创建 Run 时写入数据库的模型名，来自服务端配置。
	RunModel string
	// AsyncTaskBudget 是异步任务的服务端最长执行预算；0 表示未装配异步能力。
	AsyncTaskBudget time.Duration
	// AsyncProfileVersion 是异步执行 profile 的版本标识，供启动装配和日志排查。
	AsyncProfileVersion string
	// AsyncPublisher 是可选的异步 Redis 投递入口；同步请求不依赖它。
	AsyncPublisher AsyncPublisher
	// AsyncProfileProvider 是可选的异步 profile 计算入口；同步请求不依赖它。
	AsyncProfileProvider AsyncProfileProvider
}

// Handler 持有 HTTP 处理所需依赖；生产门禁不注入 Agent 或业务 Store。
type Handler struct {
	// agent 为 nil 表示模型未配置：影响执行请求，不影响健康检查和查询。
	agent *agent.Agent
	// store 是会话/消息/Run 的持久化入口，构造时保证非 nil。
	store persistenceStore
	// members 是团队成员管理入口；生产构造器保证其非 nil。
	members teamMemberStore
	// approvals 是审批入口；第 6 步装配生产构造器。
	approvals         approvalStore
	approvalDecisions approvalDecisionRunner
	issueRechecker    tool.IdentityRechecker
	// login 仅供认证入口使用；原业务组件和独立门禁组件不装配它。
	login loginService
	// identity 完成验签和当前身份检查，不提供业务资源授权或缓存权限。
	identity identityService
	// logger 用于每个请求的结束日志，构造时保证非 nil。
	logger *slog.Logger
	// config 是请求超时与 Run 模型等运行参数。
	config HandlerConfig
	// asyncPublisher 和 asyncProfileProvider 是可选异步能力；同步路径不访问它们。
	asyncPublisher       AsyncPublisher
	asyncProfileProvider AsyncProfileProvider

	// ID 生成函数私有化，仅同包测试替换，用于确定性覆盖随机源失败。
	newRequestID      func() (string, error)
	newRunID          func() (string, error)
	newConversationID func() (string, error)
	newMessageID      func() (string, error)
}

// newHandler 构造业务 Handler；认证入口与组件测试共用同一套校验。
// 生产必须再装配登录/身份服务，不能直接暴露此函数。
func newHandler(
	agentRunner *agent.Agent,
	persistence persistenceStore,
	logger *slog.Logger,
	config HandlerConfig,
) (*Handler, error) {
	if persistence == nil {
		return nil, errors.New("httpapi: persistence store must not be nil")
	}
	if config.AgentRequestTimeout <= 0 {
		return nil, errors.New("httpapi: agent request timeout must be greater than 0")
	}
	if config.PersistenceTimeout <= 0 {
		return nil, errors.New("httpapi: persistence timeout must be greater than 0")
	}
	if config.AsyncTaskBudget < 0 {
		return nil, errors.New("httpapi: async task budget must not be negative")
	}
	config.RunModel = strings.TrimSpace(config.RunModel)
	if config.RunModel == "" || !validText(config.RunModel) {
		return nil, errors.New("httpapi: run model must be a non-empty valid text")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		agent: agentRunner, store: persistence, logger: logger, config: config,
		asyncPublisher: config.AsyncPublisher, asyncProfileProvider: config.AsyncProfileProvider,
		newRequestID: newRequestID, newRunID: newRunID,
		newConversationID: newConversationID, newMessageID: newMessageID,
	}, nil
}

// ServeHTTP 按精确路径分发已有业务请求，仅用于保留组件行为及其回归验证。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route, id := routeForPath(r.URL.Path)
	switch route {
	case routeHealth:
		h.serveHealth(w, r)
	case routeAgent:
		h.serveAgent(w, r)
	case routeConversations:
		h.serveCreateConversation(w, r)
	case routeMessages:
		if r.Method == http.MethodPost {
			h.serveCreateMessage(w, r, id)
		} else {
			h.serveQueryMessages(w, r, id)
		}
	case routeRuns:
		if r.Method == http.MethodPost {
			h.serveCreateRun(w, r, id)
		} else {
			h.serveQueryRuns(w, r, id)
		}
	case routeConversation:
		h.serveQueryConversation(w, r, id)
	case routeRun:
		h.serveQueryRun(w, r, id)
	case routeRunCancel:
		closeUnreadBody(w, r)
		writeError(w, http.StatusServiceUnavailable, "", "", codeAsyncNotReady, "async run cancellation is not ready")
	default:
		closeUnreadBody(w, r)
		writeError(w, http.StatusNotFound, "", "", codeNotFound, "route not found")
	}
}

// routeForPath 不清洗或重定向路径，保留既有精确匹配及非法 ID 的 404 行为。
func routeForPath(path string) (routeKind, string) {
	switch path {
	case healthPath:
		return routeHealth, ""
	case loginPath:
		return routeLogin, ""
	case identityPath:
		return routeIdentity, ""
	case agentPath:
		return routeAgent, ""
	case conversationsPath:
		return routeConversations, ""
	case teamMembersPath:
		return routeTeamMembers, ""
	case teamMemberSetRolePath:
		return routeTeamMemberSetRole, ""
	case teamMemberRemovePath:
		return routeTeamMemberRemove, ""
	case approvalsPath:
		return routeApprovals, ""
	}
	if id, tail, ok := approvalSubresourcePath(path); ok {
		switch tail {
		case "":
			return routeApproval, id
		case "approve":
			return routeApprovalApprove, id
		case "reject":
			return routeApprovalReject, id
		}
	}
	if id, resource, ok := conversationSubresourcePath(path); ok {
		switch resource {
		case conversationMessagesResource:
			return routeMessages, id
		case conversationRunsResource:
			return routeRuns, id
		}
	}
	if id, ok := queryDetailPath(path, conversationsPath); ok {
		return routeConversation, id
	}
	// 核对只接受服务端生成的 Run ID，历史详情仍沿用原有的单段路径规则。
	if id, ok := runReconcilePath(path); ok {
		return routeRunReconcile, id
	}
	if id, ok := runActionPath(path, "cancel"); ok {
		return routeRunCancel, id
	}
	if id, ok := queryDetailPath(path, runsPath); ok {
		return routeRun, id
	}
	return routeUnknown, ""
}

// runActionPath 精确解析 /runs/<id>/<action>，拒绝空 ID、额外路径段和尾斜杠。
func runActionPath(path, action string) (string, bool) {
	rest, ok := strings.CutPrefix(path, runsPath+"/")
	if !ok {
		return "", false
	}
	id, tail, found := strings.Cut(rest, "/")
	return id, found && id != "" && tail == action && validText(id)
}

// serveHealth 只表示 HTTP 进程可以响应，不检查模型或其它外部依赖。
func (h *Handler) serveHealth(w http.ResponseWriter, r *http.Request) {
	closeUnreadBody(w, r)

	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, errorResponse{
			Error: errorDetail{Code: codeMethodNotAllowed, Message: "method not allowed"},
		})
		return
	}

	writeJSON(w, http.StatusOK, healthResponse{Status: "ok"})
}

// writeJSON 写出 JSON 响应。编码结果末尾带一个换行，属于合法 JSON 文本。
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	// 响应头已经写出，这里的编码错误只可能是数据本身不可序列化，
	// 当前响应体都由本包定义，不存在该情况。
	_ = json.NewEncoder(w).Encode(payload)
}

// writeError 写出统一错误结构；requestID / runID 为空时不输出对应字段。
func writeError(w http.ResponseWriter, status int, requestID, runID, code, message string) {
	if requestID != "" {
		w.Header().Set(requestIDHeader, requestID)
	}

	writeJSON(w, status, errorResponse{
		RequestID: requestID,
		RunID:     runID,
		Error:     errorDetail{Code: code, Message: message},
	})
}

// conversationSubresourcePath 解析 /conversations/<id>/<resource>。
//
// 只接受 messages 与 runs；空 ID、额外斜杠、尾斜杠、非法 UTF-8/NUL 的 ID
// 一律视为未匹配路由（404）。
func conversationSubresourcePath(path string) (conversationID, resource string, ok bool) {
	prefix := conversationsPath + "/"
	if !strings.HasPrefix(path, prefix) {
		return "", "", false
	}

	rest := strings.TrimPrefix(path, prefix)
	id, tail, found := strings.Cut(rest, "/")
	if !found || id == "" || strings.Contains(tail, "/") || !validText(id) {
		return "", "", false
	}

	switch tail {
	case conversationMessagesResource, conversationRunsResource:
		return id, tail, true
	}
	return "", "", false
}

// approvalSubresourcePath 精确解析 /approvals/<id>[/approve|/reject]。
// 在认证和读取正文前拒绝非法审批 ID、额外路径段和尾斜杠。
func approvalSubresourcePath(path string) (id, tail string, ok bool) {
	rest, found := strings.CutPrefix(path, approvalsPath+"/")
	if !found || rest == "" || !validText(rest) {
		return "", "", false
	}
	id, tail, hasTail := strings.Cut(rest, "/")
	if !validApprovalHTTPID(id) {
		return "", "", false
	}
	if !hasTail {
		return id, "", true
	}
	if tail != "approve" && tail != "reject" {
		return "", "", false
	}
	return id, tail, true
}

// queryDetailPath 解析集合下的单个详情路径，拒绝空 ID 与多余路径段。
func queryDetailPath(path, collection string) (string, bool) {
	id, found := strings.CutPrefix(path, collection+"/")
	return id, found && id != "" && !strings.Contains(id, "/") && validText(id)
}
