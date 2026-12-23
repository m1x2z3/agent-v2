package queue

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"agent-v2/internal/agent"
	"agent-v2/internal/auth"
	"agent-v2/internal/llm"
	"agent-v2/internal/store"
	"agent-v2/internal/tool"
)

var (
	ErrWorkerMessage = errors.New("queue: worker message was not handled")
	ErrWorkerAck     = errors.New("queue: worker acknowledgement was not confirmed")
	ErrWorkerClaimed = errors.New("queue: worker claimed run awaiting execution")
	ErrWorkerRunning = errors.New("queue: worker run is already running")
)

// WorkerStore 是单条消费编排所需的最小 Store 边界。
// Worker 不直接访问数据库连接，也不根据 Stream 字段自行修改 Run 状态。
type WorkerStore interface {
	ClaimAsyncRun(context.Context, store.AsyncWorkerClaimParams) (store.AsyncWorkerClaimResult, error)
}

// WorkerExecutionStore 是 Worker 完成领取后所需的最小业务收尾边界。
type WorkerExecutionStore interface {
	WorkerStore
	FinishRun(context.Context, store.FinishRunParams) (store.Run, error)
	FailRun(context.Context, store.FailRunParams) (store.Run, error)
	FinishIssueDraftNeedInput(context.Context, store.IssueDraftNeedInputParams) error
	FailIssueDraft(context.Context, store.FailIssueDraftParams) error
	PauseIssueRun(context.Context, store.PauseIssueRunParams, io.Reader) (store.Approval, error)
}

// WorkerAgent 是三种异步模式共用的已有 Agent 入口。
type WorkerAgent interface {
	Run(context.Context, string) (agent.Result, error)
	RunWithModel(context.Context, string, string) (agent.Result, error)
	RunDocuments(context.Context, string) (agent.Result, error)
	RunDocumentsWithModel(context.Context, string, string) (agent.Result, error)
	PrepareIssueDraft(context.Context, tool.IdentityRechecker, string) (agent.IssueDraftResult, error)
	PrepareIssueDraftWithModel(context.Context, tool.IdentityRechecker, string, string) (agent.IssueDraftResult, error)
}

// WorkerIdentity 提供后台身份复查和 Issue 草拟期间的再次复查。
type WorkerIdentity interface {
	tool.IdentityRechecker
	RecheckBoundIdentity(context.Context, string, string, time.Time) (auth.CurrentIdentity, error)
}

// WorkerProfileProvider 提供 Worker 当前使用的异步执行 profile 摘要。
// Worker 只比较摘要，不读取或记录 Prompt、工具参数和密钥。
type WorkerProfileProvider interface {
	ProfileHash(store.RunMode) (string, error)
}

// Worker 负责把一条 Redis Stream 消息交给数据库领取逻辑，并按数据库事实决定 ACK。
//
// Worker 只在数据库领取成功后执行已有 Agent，并在业务收尾确认后 ACK。
type Worker struct {
	redis    ConsumerRedis
	store    WorkerExecutionStore
	stream   string
	group    string
	consumer string
	block    time.Duration
	agent    WorkerAgent
	identity WorkerIdentity
	profile  WorkerProfileProvider
	random   io.Reader
}

// ready 判断 Worker 是否具备处理消息所需的 Redis、Store 和拓扑配置。
func (w *Worker) ready() bool {
	return w != nil && w.redis != nil && w.store != nil &&
		w.stream != "" && w.group != "" && w.consumer != "" &&
		w.block > 0
}

// redisReady 判断只依赖 Redis 的 Worker 操作是否具备执行条件。
func (w *Worker) redisReady() bool {
	return w != nil && w.redis != nil &&
		w.stream != "" && w.group != "" && w.consumer != "" &&
		w.block > 0
}

// NewWorker 创建一个固定 Stream/Consumer Group 的 Worker。
// Stream、Group 和 Consumer 都由服务端配置提供，消息不能覆盖这些拓扑参数。
func NewWorker(redis ConsumerRedis, st WorkerExecutionStore, stream, group, consumer string, block time.Duration,
	runner WorkerAgent, identity WorkerIdentity, profile WorkerProfileProvider) (*Worker, error) {
	if redis == nil || st == nil || stream == "" || group == "" || consumer == "" ||
		block <= 0 || runner == nil || identity == nil || profile == nil {
		return nil, ErrWorkerMessage
	}
	return &Worker{
		redis: redis, store: st, stream: stream, group: group, consumer: consumer,
		block: block, agent: runner, identity: identity, profile: profile, random: rand.Reader,
	}, nil
}

// WorkerMessageStatus 描述单条消息在本步骤的数据库处理结果。
type WorkerMessageStatus string

const (
	WorkerMessageNoMessage      WorkerMessageStatus = "no_message"
	WorkerMessageClaimed        WorkerMessageStatus = "claimed"
	WorkerMessageAlreadyHandled WorkerMessageStatus = "already_handled"
	WorkerMessageExpired        WorkerMessageStatus = "expired"
	WorkerMessageRunning        WorkerMessageStatus = "running"
	WorkerMessageAcked          WorkerMessageStatus = "acked"
)

// WorkerMessageResult 不包含问题正文、模型输出、工具数据或 Redis 原始诊断。
type WorkerMessageResult struct {
	StreamID string
	Status   WorkerMessageStatus
	Acked    bool
}

func (WorkerMessageResult) String() string   { return "queue.WorkerMessageResult{redacted}" }
func (WorkerMessageResult) GoString() string { return "queue.WorkerMessageResult{redacted}" }

// EnsureGroup 在进入消费循环前确认固定 Consumer Group 已创建。
func (w *Worker) EnsureGroup(ctx context.Context) error {
	if !w.redisReady() || ctx == nil {
		return ErrWorkerMessage
	}
	return w.redis.EnsureConsumerGroup(ctx, w.stream, w.group)
}

// PendingSummary 返回当前 Consumer Group 的 Pending 数量，不读取消息正文。
func (w *Worker) PendingSummary(ctx context.Context) (RedisPendingSummary, error) {
	if !w.redisReady() || ctx == nil {
		return RedisPendingSummary{}, ErrWorkerMessage
	}
	return w.redis.PendingSummary(ctx, w.stream, w.group)
}

// ConsumeOne 阻塞读取最多一条新消息，并按单条消息控制流处理它。
//
// 关键顺序：确认消费组 -> XREADGROUP -> 严格解码 -> Store 原子领取 ->
// 创建任务 Context -> Agent 分流与数据库收尾 -> 只有收尾成功才 ACK。
func (w *Worker) ConsumeOne(ctx context.Context) (WorkerMessageResult, error) {
	if !w.ready() || ctx == nil {
		return WorkerMessageResult{}, ErrWorkerMessage
	}
	if err := w.EnsureGroup(ctx); err != nil {
		return WorkerMessageResult{}, err
	}
	message, found, err := w.redis.ReadConsumerMessage(ctx, w.stream, w.group, w.consumer, w.block)
	if err != nil {
		return WorkerMessageResult{}, err
	}
	if !found {
		return WorkerMessageResult{Status: WorkerMessageNoMessage}, nil
	}
	return w.ProcessMessage(ctx, message)
}

// Run 持续消费新消息，直到 Worker Context 被取消。
//
// 单条处理错误不会把 Pending 消息标记为成功；循环继续等待后续消息，
// 只有父 Context 取消或 Redis 消费组初始化失败才退出主循环。
func (w *Worker) Run(ctx context.Context) error {
	if !w.ready() || ctx == nil {
		return ErrWorkerMessage
	}
	if err := w.EnsureGroup(ctx); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := w.ConsumeOne(ctx)
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// 单条消息错误已经保留 Pending；短暂退避避免 Redis 故障时占满 CPU。
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// ProcessMessage 处理已经从 Redis 读取的一条消息。
//
// 解析失败、绑定不一致、pending/unknown 或数据库结果不确定时都不 ACK；
// 终态重放和过期收尾只有在数据库提交成功后才补 ACK，Claimed 会进入执行和业务收尾。
func (w *Worker) ProcessMessage(ctx context.Context, message RedisStreamMessage) (WorkerMessageResult, error) {
	if !w.ready() || ctx == nil {
		return WorkerMessageResult{}, ErrWorkerMessage
	}
	entry, err := DecodeConsumerEntry(message)
	if err != nil {
		return WorkerMessageResult{StreamID: message.ID}, errors.Join(ErrWorkerMessage, err)
	}
	claim, err := w.store.ClaimAsyncRun(ctx, asyncWorkerClaimParams(entry))
	if err != nil {
		if errors.Is(err, store.ErrAsyncRunInProgress) {
			return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageRunning}, errors.Join(ErrWorkerRunning, err)
		}
		return WorkerMessageResult{StreamID: entry.StreamID}, errors.Join(ErrWorkerMessage, err)
	}

	switch {
	case claim.AlreadyHandled:
		return w.acknowledge(ctx, entry.StreamID, WorkerMessageAlreadyHandled)
	case claim.Expired:
		return w.acknowledge(ctx, entry.StreamID, WorkerMessageExpired)
	case claim.Claimed:
		return w.executeClaimed(ctx, entry, claim)
	default:
		return WorkerMessageResult{StreamID: entry.StreamID}, ErrWorkerMessage
	}
}

// executeClaimed 在领取提交后执行 Agent，并在数据库确认业务收尾后补 ACK。
//
// 关键顺序：按 Run deadline 建立任务 Context -> 复查数据库绑定身份 ->
// 调用已有模式入口 -> 写成功/失败或审批挂起结果 -> 只有收尾成功才 ACK。
func (w *Worker) executeClaimed(ctx context.Context, entry ConsumerEntry, claim store.AsyncWorkerClaimResult) (WorkerMessageResult, error) {
	execution := claim.Execution
	if execution == nil {
		return WorkerMessageResult{StreamID: entry.StreamID}, ErrWorkerMessage
	}
	// 先比较当前服务端 profile 与 Run 创建时的固定摘要；不一致时只写失败证据并 ACK，
	// 不能让旧任务使用新配置调用模型、工具或审批流程。
	currentProfile, profileErr := w.profile.ProfileHash(execution.Mode)
	if profileErr != nil || currentProfile != execution.ProfileHash {
		code := "ASYNC_PROFILE_MISMATCH"
		if profileErr != nil {
			code = "ASYNC_PROFILE_UNAVAILABLE"
		}
		if ctx.Err() != nil {
			return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, ctx.Err()
		}
		if closeErr := w.failExecution(ctx, execution, code, "worker", "profile"); closeErr != nil {
			return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, closeErr
		}
		return w.acknowledge(ctx, entry.StreamID, WorkerMessageClaimed)
	}
	taskCtx, cancel := context.WithDeadline(ctx, execution.DeadlineAt)
	defer cancel()
	identity, err := w.identity.RecheckBoundIdentity(taskCtx, execution.CreatedBy, execution.TenantID, execution.DeadlineAt)
	if err != nil {
		if ctx.Err() != nil {
			return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, ctx.Err()
		}
		if errors.Is(taskCtx.Err(), context.DeadlineExceeded) {
			return w.failAfterDeadline(ctx, entry, execution)
		}
		if closeErr := w.failExecution(ctx, execution, "ASYNC_IDENTITY_RECHECK_FAILED", "identity", "recheck"); closeErr != nil {
			return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, closeErr
		}
		return w.acknowledge(ctx, entry.StreamID, WorkerMessageClaimed)
	}
	executionCtx, err := auth.WithIdentity(taskCtx, identity)
	if err != nil {
		if errors.Is(taskCtx.Err(), context.DeadlineExceeded) {
			return w.failAfterDeadline(ctx, entry, execution)
		}
		return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, err
	}
	if _, err := auth.Authorize(executionCtx, auth.OperationRunAgent); err != nil {
		if ctx.Err() != nil {
			return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, ctx.Err()
		}
		if errors.Is(taskCtx.Err(), context.DeadlineExceeded) {
			return w.failAfterDeadline(ctx, entry, execution)
		}
		if closeErr := w.failExecution(ctx, execution, "ASYNC_PERMISSION_DENIED", "authorization", "run_agent"); closeErr != nil {
			return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, closeErr
		}
		return w.acknowledge(ctx, entry.StreamID, WorkerMessageClaimed)
	}

	switch execution.Mode {
	case store.RunModeAuto, store.RunModeDocuments:
		return w.executeStandard(ctx, executionCtx, entry, execution)
	case store.RunModeCreateIssue:
		return w.executeIssueDraft(ctx, executionCtx, entry, execution)
	default:
		return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, ErrWorkerMessage
	}
}

func (w *Worker) executeStandard(ctx, executionCtx context.Context, entry ConsumerEntry, execution *store.AsyncWorkerExecution) (WorkerMessageResult, error) {
	var (
		result agent.Result
		err    error
	)
	if execution.Mode == store.RunModeDocuments {
		result, err = w.agent.RunDocumentsWithModel(executionCtx, execution.Question, execution.Model)
	} else {
		result, err = w.agent.RunWithModel(executionCtx, execution.Question, execution.Model)
	}
	if err != nil {
		if ctx.Err() != nil {
			return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, ctx.Err()
		}
		if errors.Is(executionCtx.Err(), context.DeadlineExceeded) {
			return w.failAfterDeadline(ctx, entry, execution)
		}
		stage, op := workerAgentStage(err)
		if closeErr := w.failClaimed(ctx, execution, "ASYNC_AGENT_FAILED", stage, op); closeErr != nil {
			return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, closeErr
		}
		return w.acknowledge(ctx, entry.StreamID, WorkerMessageClaimed)
	}
	if err := executionCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return w.failAfterDeadline(ctx, entry, execution)
		}
		return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, err
	}
	messageID, err := workerMessageID(w.random)
	if err != nil {
		return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, err
	}
	_, err = w.store.FinishRun(executionCtx, store.FinishRunParams{
		TenantID: execution.TenantID, UserID: execution.CreatedBy, RunID: execution.RunID,
		AssistantMessageID: messageID, Answer: result.Answer.Answer, AnalysisSummary: result.Analysis.Summary,
		ToolCalls: workerToolCalls(result.ToolCalls), TokenUsage: workerTokenUsage(result.Usage),
		Mode: execution.Mode, DocumentAnswer: workerDocumentAnswer(result.DocumentAnswer),
	})
	if err != nil {
		return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, err
	}
	return w.acknowledge(ctx, entry.StreamID, WorkerMessageClaimed)
}

func (w *Worker) executeIssueDraft(ctx, executionCtx context.Context, entry ConsumerEntry, execution *store.AsyncWorkerExecution) (WorkerMessageResult, error) {
	draft, err := w.agent.PrepareIssueDraftWithModel(
		executionCtx, w.identity, execution.Question, execution.Model,
	)
	if err != nil {
		if ctx.Err() != nil {
			return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, ctx.Err()
		}
		if errors.Is(executionCtx.Err(), context.DeadlineExceeded) {
			return w.failAfterDeadline(ctx, entry, execution)
		}
		stage, op := workerAgentStage(err)
		if closeErr := w.failIssueDraft(ctx, execution, "ASYNC_AGENT_FAILED", stage, op); closeErr != nil {
			return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, closeErr
		}
		return w.acknowledge(ctx, entry.StreamID, WorkerMessageClaimed)
	}
	if err := executionCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return w.failAfterDeadline(ctx, entry, execution)
		}
		return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, err
	}
	switch {
	case draft.NeedInput != nil && draft.ApprovalRequired == nil:
		err = w.store.FinishIssueDraftNeedInput(executionCtx, store.IssueDraftNeedInputParams{
			TenantID: execution.TenantID, UserID: execution.CreatedBy, RunID: execution.RunID,
			TokenUsage: workerTokenUsage(draft.NeedInput.Usage),
		})
	case draft.ApprovalRequired != nil && draft.NeedInput == nil:
		_, err = w.store.PauseIssueRun(executionCtx, store.PauseIssueRunParams{
			TenantID: execution.TenantID, UserID: execution.CreatedBy, RunID: execution.RunID,
			ApproverUserID: execution.ApproverUserID, Title: draft.ApprovalRequired.Title,
			Description: draft.ApprovalRequired.Description, Kind: store.IssueKind(draft.ApprovalRequired.Kind),
			TokenUsage: workerTokenUsage(draft.ApprovalRequired.Usage),
		}, w.random)
	default:
		err = store.ErrInvalidApprovalData
	}
	if err != nil {
		return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, err
	}
	return w.acknowledge(ctx, entry.StreamID, WorkerMessageClaimed)
}

func (w *Worker) failAfterDeadline(ctx context.Context, entry ConsumerEntry, execution *store.AsyncWorkerExecution) (WorkerMessageResult, error) {
	// 任务期限已由独立 Context 确认超时，使用父 Context 写入固定失败终态，避免把迟到结果标为成功。
	closeErr := w.failExecution(ctx, execution, "ASYNC_RUN_EXPIRED", "worker", "execute")
	if closeErr != nil {
		return WorkerMessageResult{StreamID: entry.StreamID, Status: WorkerMessageClaimed}, closeErr
	}
	return w.acknowledge(ctx, entry.StreamID, WorkerMessageClaimed)
}

func (w *Worker) failExecution(ctx context.Context, execution *store.AsyncWorkerExecution, code, stage, op string) error {
	if execution.Mode == store.RunModeCreateIssue {
		return w.failIssueDraft(ctx, execution, code, stage, op)
	}
	return w.failClaimed(ctx, execution, code, stage, op)
}

func (w *Worker) failClaimed(ctx context.Context, execution *store.AsyncWorkerExecution, code, stage, op string) error {
	_, err := w.store.FailRun(ctx, store.FailRunParams{
		TenantID: execution.TenantID, UserID: execution.CreatedBy, RunID: execution.RunID,
		Status: store.RunStatusFailed, ErrorCode: code, ErrorStage: stage, ErrorOp: op,
	})
	return err
}

func (w *Worker) failIssueDraft(ctx context.Context, execution *store.AsyncWorkerExecution, code, stage, op string) error {
	return w.store.FailIssueDraft(ctx, store.FailIssueDraftParams{
		TenantID: execution.TenantID, UserID: execution.CreatedBy, RunID: execution.RunID,
		ErrorCode: code, ErrorStage: stage, ErrorOp: op,
	})
}

func workerAgentStage(err error) (string, string) {
	var stageErr *agent.StageError
	if errors.As(err, &stageErr) {
		return string(stageErr.Stage), stageErr.Op
	}
	return "agent", "execute"
}

func workerMessageID(random io.Reader) (string, error) {
	raw := make([]byte, 16)
	if _, err := io.ReadFull(random, raw); err != nil {
		return "", fmt.Errorf("queue: generate assistant message id: %w", err)
	}
	return "msg_" + hex.EncodeToString(raw), nil
}

func workerToolCalls(calls []agent.ToolCall) []store.FinishToolCallParams {
	out := make([]store.FinishToolCallParams, 0, len(calls))
	for _, call := range calls {
		out = append(out, store.FinishToolCallParams{
			ToolName: call.ToolName, Arguments: call.Arguments, Output: call.Output,
		})
	}
	return out
}

func workerTokenUsage(usage *llm.Usage) *store.TokenUsage {
	if usage == nil {
		return nil
	}
	return &store.TokenUsage{
		PromptTokens: usage.PromptTokens, CompletionTokens: usage.CompletionTokens,
		TotalTokens: usage.TotalTokens,
	}
}

func workerDocumentAnswer(answer *agent.DocumentAnswer) *store.DocumentAnswer {
	if answer == nil {
		return nil
	}
	out := &store.DocumentAnswer{Status: answer.Status, Reason: answer.Reason}
	if answer.Citations != nil {
		out.Citations = make([]store.DocumentCitation, len(answer.Citations))
		for i, citation := range answer.Citations {
			out.Citations[i] = store.DocumentCitation{
				DocumentID: citation.DocumentID, VersionID: citation.VersionID, Sequence: citation.Sequence,
				HeadingPath: append([]string(nil), citation.HeadingPath...),
				StartByte:   citation.StartByte, EndByte: citation.EndByte,
				StartLine: citation.StartLine, EndLine: citation.EndLine,
			}
		}
	}
	return out
}

func (w *Worker) acknowledge(ctx context.Context, streamID string, status WorkerMessageStatus) (WorkerMessageResult, error) {
	// ACK 只在数据库已经确认终态或过期失败后执行；Redis 返回未确认时仍按未 ACK 处理。
	acked, err := w.redis.AckConsumerMessage(ctx, w.stream, w.group, streamID)
	if err != nil {
		return WorkerMessageResult{StreamID: streamID, Status: status}, errors.Join(ErrWorkerAck, err)
	}
	if !acked {
		return WorkerMessageResult{StreamID: streamID, Status: status}, ErrWorkerAck
	}
	return WorkerMessageResult{StreamID: streamID, Status: WorkerMessageAcked, Acked: true}, nil
}

func asyncWorkerClaimParams(entry ConsumerEntry) store.AsyncWorkerClaimParams {
	return store.AsyncWorkerClaimParams{
		TenantID: entry.TenantID, RunID: entry.RunID, ConversationID: entry.ConversationID,
		UserMessageID: entry.UserMessageID, RequestID: entry.RequestID, CreatedBy: entry.CreatedBy,
		Mode: store.RunMode(entry.Mode), Model: entry.Model, ContractVersion: entry.ContractVersion,
		ConfigVersionID: entry.ConfigVersionID, ConfigRevision: entry.ConfigRevision,
		ConfigManifestHash: entry.ConfigManifestHash,
		DeadlineAt:         entry.DeadlineAt, ProfileHash: entry.ProfileHash, InputHash: entry.InputHash,
		ApproverUserID: entry.ApproverUserID, ExecutionVersion: entry.ExecutionVersion,
		StreamID: entry.StreamID,
	}
}
