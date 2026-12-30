// Package state 是 relay 子包之间共享的叶子包，承载跨包共享的数据结构、
// pipeline phase 枚举、relay mode 枚举、Dispatcher 接口以及哨兵 error。
//
// 它只依赖 stdlib + 第三方（gin/zap）+ 项目内更底层的叶子包
// （models / pkg/app / agent/relay/codec / agent/relay/trace），
// 自身不 import relay / pipeline / backend 任何子包。
//
// 设计目的：打破 relay → pipeline/* → relay 与 relay → backend → relay 的循环
// 依赖。pipeline 子包（ctxbuild / plan / exec / publish）和 backend 子包
// （native / passthrough / legacy / dispatcher）都从此包取共享类型。
package state

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/VaalaCat/ai-gateway/internal/agent/relay/firstresponse"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/inflight"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/trace"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/attemptproxy"
	"github.com/VaalaCat/llmkit"
)

// Phase 是 pipeline 外层阶段（4 个），跟 attempt 内部的 Stage 严格区分。
type Phase int

const (
	PhaseNone Phase = iota
	PhaseCtxBuild
	PhasePlan
	PhaseExecute
)

// RelayMode describes the relay path taken for a request.
// 取值固定 3 种：native / passthrough / legacy。由 ModePicker 在 Planner 阶段填入
// Attempt.Mode，下游 Dispatcher 据此选择 backend 实现。
type RelayMode = attemptproxy.ExecutionMode

const (
	ModeNative      = attemptproxy.ModeNative
	ModePassthrough = attemptproxy.ModePassthrough
	ModeLegacy      = attemptproxy.ModeLegacy
)

// ChannelSource 标识 Attempt 来自 admin shared channel 还是用户 BYOK private channel。
// 在 publish 阶段决定 usage_log 写 channel_id 还是 private_channel_id。
// Pool 阶段由 lister 在装配 ScoredCandidate 时填入；Solver 透传到 Attempt。
type ChannelSource = attemptproxy.ChannelSource

const (
	SourceAdmin   = attemptproxy.SourceAdmin
	SourcePrivate = attemptproxy.SourcePrivate
)

// RelayContext 跟 master app.Context 同源风格：内嵌 *gin.Context + 强类型字段。
// 4 个 Phase 阶段沿途读写同一个 RelayContext，避免参数列表越来越长。
type RelayContext struct {
	*gin.Context

	Agent app.AgentApplication

	Input     RelayInput
	State     *RelayState
	Resources *RequestResources
	// Inflight 是该请求在 in-flight 注册表里的句柄;可能为 nil(无注册表时)。
	Inflight *inflight.Entry
}

// RelayInput 是请求级输入，由 ctxBuilder 装配；之后只有 onRequest 脚本改写请求体时，
// 会重新提取 Body、Model、IsStream 和 ToolCalls，其余字段不再改。
type RelayInput struct {
	ToolCalls        llmkit.ToolCallRequestInfo
	RequestID        string
	StartTime        time.Time
	UserInfo         *app.UserInfo
	Body             []byte
	Model            string
	IsStream         bool
	InboundProto     llmkit.Protocol
	ForcedChannelID  uint
	BodyLimits       app.BodyLimits
	HardSelector     app.AgentSelector
	AffinityIdentity AffinityIdentity
}

// AffinityIdentity 是从请求中识别出的路由粘性身份。Partition 明确哪些请求
// 维度参与隔离；后续 Header / Body finder 可按各自协议返回不同组合。
type AffinityIdentity struct {
	Key       string
	Partition AffinityPartition
}

type AffinityPartition struct {
	ByUser  bool
	ByToken bool
	ByModel bool
}

var (
	ErrRequestResourcesClosed = errors.New("request resources closed")
	ErrRequestBodyUnavailable = errors.New("request body unavailable")
)

type requestBodyError struct {
	code  string
	cause error
}

func (e *requestBodyError) Error() string         { return e.code }
func (e *requestBodyError) BodyErrorCode() string { return e.code }
func (e *requestBodyError) Unwrap() error         { return e.cause }

func requestBodyFailure(cause error) error {
	return &requestBodyError{code: "body_store_failed", cause: cause}
}

func requestBodyCaptureFailure(cause error) error {
	var coded interface{ BodyErrorCode() string }
	if errors.As(cause, &coded) && coded.BodyErrorCode() == "body_too_large" {
		return &requestBodyError{code: "body_too_large", cause: cause}
	}
	return requestBodyFailure(cause)
}

type RequestResources struct {
	mu        sync.RWMutex
	body      app.ReplayBody
	closed    bool
	closeOnce sync.Once
	closeErr  error
}

func (r *RequestResources) Body() app.ReplayBody {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.body
}

func (r *RequestResources) Replace(
	ctx context.Context,
	store app.BodyStore,
	src io.Reader,
	limits app.BodyLimits,
) error {
	next, err := captureReplayBody(ctx, store, src, limits)
	if err != nil {
		return err
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = next.Close()
		return ErrRequestResourcesClosed
	}
	old := r.body
	r.body = next
	r.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// CaptureAndReplaceWithReader prepares both the replay body and its first reader
// before atomically replacing the currently owned body.
func (r *RequestResources) CaptureAndReplaceWithReader(
	ctx context.Context,
	store app.BodyStore,
	src io.Reader,
	limits app.BodyLimits,
) (app.ReplayBody, io.ReadCloser, error) {
	next, err := captureReplayBody(ctx, store, src, limits)
	if err != nil {
		return nil, nil, requestBodyCaptureFailure(err)
	}
	reader, err := next.Open()
	if err != nil {
		return nil, nil, requestBodyFailure(errors.Join(err, closePreparedReplayBody(ctx, next)))
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, nil, requestBodyFailure(errors.Join(
			ErrRequestResourcesClosed,
			reader.Close(),
			closePreparedReplayBody(ctx, next),
		))
	}
	old := r.body
	r.body = next
	r.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return next, reader, nil
}

type closeAndWaitReplayBody interface {
	CloseAndWait(context.Context) error
}

func closePreparedReplayBody(ctx context.Context, body app.ReplayBody) error {
	if closer, ok := body.(closeAndWaitReplayBody); ok {
		return closer.CloseAndWait(ctx)
	}
	// Generic ReplayBody implementations have no Store owner that can outlive
	// this call, so close synchronously instead of detaching an unowned goroutine.
	return body.Close()
}

func captureReplayBody(
	ctx context.Context,
	store app.BodyStore,
	src io.Reader,
	limits app.BodyLimits,
) (app.ReplayBody, error) {
	if store == nil {
		return nil, ErrRequestBodyUnavailable
	}
	body, err := store.Capture(ctx, src, limits)
	if err != nil {
		return nil, err
	}
	if body == nil {
		return nil, ErrRequestBodyUnavailable
	}
	return body, nil
}

func (r *RequestResources) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		body := r.body
		r.body = nil
		r.mu.Unlock()
		if body != nil {
			r.closeErr = body.Close()
		}
	})
	return r.closeErr
}

// RelayState 是 stage 沿途累加的可变状态。
type RelayState struct {
	Recorder      *trace.Recorder
	FirstResponse *firstresponse.Tracker
	Plan          AttemptPlan
	Execution     ExecutionResult
	FailPhase     Phase
	Err           error
	// StreamOpened：限流 wait 期间已为 stream 写出 SSE 头+保活帧（但未必写过真实内容）。
	// 与 Execution.Outcome.Written（已写真实内容）区分：仅保活时仍可 fallback，
	// 最终失败要走 SSE error event 而非 JSON。
	StreamOpened bool
	// RateLimit 累积本请求的限流决策，供 publish 落 usage_log；无命中时为 nil。
	RateLimit *RateLimitRecord
	// AutoDisableTriggers accumulates internal channel auto-disable signals for usage reporting.
	AutoDisableTriggers []attemptproxy.ChannelAutoDisableTrigger
}

// RateLimitRecord 累积本请求的限流决策，供 publish 落 usage_log。
type RateLimitRecord struct {
	Decision string // allow|queued|rejected（取最严）
	WaitMs   int    // 累计排队
	Reason   string // 人话原因
	Hits     []models.RateLimitHit
}

// AttemptPlan 是 Planner 产出，Executor 按序遍历。
// 包含完整的尝试列表（已按 RetryMax 截断）以及路由解析信息。
type AttemptPlan struct {
	Attempts         []Attempt // 完整有序列表，已按 RetryMax 截断
	RoutingName      string    // 用户输入的 routing 名（无 routing 时为空）
	Trace            []string  // routing 解析路径
	HadAffinityEntry bool      // 本次规划 Lookup 命中过粘性记录（供 publish 推导 fallback）
}

// Attempt 描述一次 upstream 尝试：用哪个 channel、真实 model 名、走哪条 relay 路径。
type Attempt struct {
	Channel    *models.Channel
	RealModel  string
	Mode       RelayMode     // legacy / passthrough / native
	Source     ChannelSource // 新增；admin 表示来自 shared channel pool，private 表示用户 BYOK
	SourceID   uint          // 新增；admin → Channel.ID；private → PrivateChannel.ID
	ByAffinity bool          // 该 attempt 由粘性重排置顶
}

// AttemptResult 是一次 attempt 的完整结果，含 token 计数 / 错误 / 中间产物。
type AttemptResult struct {
	PromptTokens     int
	CompletionTokens int
	CacheReadTokens  int
	CacheWriteTokens int
	FirstResponseMs  int
	UpstreamModel    string
	Written          bool
	Err              error
	TokenSource      string
	ResponseText     string // 中间产物，给 upstream.FinalizeTokenCounts 估算 completion 用
}

// ExecutionResult 是 Executor 阶段产出：被采用的 attempt + 最终 result + 终态 error。
type ExecutionResult struct {
	LastDispatched     *DispatchedAttempt // 最后一次实际发送的计费资料
	Used               Attempt
	Outcome            AttemptResult
	Err                error
	ProviderDispatched bool                   // Dispatcher.Dispatch 至少实际进入过一次
	ExecutionAgentID   string                 // 最终采用 attempt 的实际执行 agent；未 dispatch 时不可信
	RouteSourceAgentID string                 // 拥有 Plan 并负责发布 usage 的入口 agent
	AgentRouteID       uint                   // 最终采用 attempt 的数据库 route id；hard/local 可为 0
	AgentRouteKind     string                 // none / hard / token / channel
	AgentRoutePath     app.RoutePath          // 最终采用 attempt 的 local / direct / relay
	History            []models.AttemptRecord // fallback 链路:每候选一条,Executor 累加
}

// DispatchedAttempt 保存同一次实际发送的候选、结果和执行路径。
type DispatchedAttempt struct {
	Attempt          Attempt
	Result           AttemptResult
	ExecutionAgentID string
	AgentRouteID     uint
	AgentRoutePath   app.RoutePath
}

// Dispatcher 是 Executor 调用的 attempt 派发器抽象。
// 具体实现在 backend 子包（backend.Dispatcher），通过依赖注入而非 import 反向引用，
// 避免 relay → backend → relay 的循环依赖。
type Dispatcher interface {
	Dispatch(rctx *RelayContext, a Attempt) AttemptResult
}

// ctxBuilder 阶段的 4 个哨兵 error。
// 让 ctxBuilder 返回结构化 error，外层 Phase 调度根据具体 sentinel 决定 HTTP 状态码。
var (
	ErrReadBody               = errors.New(consts.ErrReadRequestBody)
	ErrInvalidBody            = errors.New(consts.ErrInvalidRequestBody)
	ErrModelRequired          = errors.New(consts.ErrModelRequired)
	ErrInvalidForcedChannelID = errors.New("invalid X-Channel-ID")
	ErrInvalidAgentSelector   = errors.New("invalid agent selector")
)

// Planner 阶段的 4 个哨兵 error。
//   - ErrNoRoutableModel: ChainBuilder 解析 routing 链完全失败（cycle / depth exceeded / 空 model），
//     上层应回 404 "no available real model after routing"。
//   - ErrNoChannelAvailable: 非 routing 路径下，唯一 realModel 没有可用 channel，
//     或 RetryMax <= 0 导致 Attempts 容量为 0，上层应回 404 "no channel available for model"。
//   - ErrModelNotAllowed: 非 routing 路径下，唯一 realModel 二次白名单不通过，
//     上层回 404 "model not allowed: <name>"，对齐老主循环非 routing 路径白名单二次检查分支。
//   - ErrRoutingFallback: routing 路径走完整条链（含 whitelist exhaust 路径）后没产出任何
//     attempt，对齐老 main:handler.go routing 兜底分支的 "lastErr==nil → 502 +
//     no available channels"。该 sentinel 是 spec §4 表上的例外新增，对应一种现状的边界码：
//     routing 把一切都耗光后老代码走 502 而不是 404。
var (
	ErrNoRoutableModel    = errors.New("no routable model after routing")
	ErrNoChannelAvailable = errors.New("no channel available for model")
	ErrModelNotAllowed    = errors.New("model not allowed")
	ErrRoutingFallback    = errors.New(consts.ErrNoChannelAvailable) // "no available channels"
)

// ErrInsufficientQuota 是 quota-gate filter 阶段的哨兵 error：
// 整条候选链里只剩付费 channel、且用户余额不足以保留 → planner 返回该 sentinel，
// StatusFromState 映射到 HTTP 402 Payment Required。
var ErrInsufficientQuota = errors.New(consts.ErrInsufficientQuota)

// ErrBYOKOnlyNoChannel 是 byok_only filter 阶段的哨兵 error：
// token 开启 BYOKOnly 但该模型下无任何可用私有渠道 → planner 返回该 sentinel，
// StatusFromState 映射到 HTTP 404 Not Found。
var ErrBYOKOnlyNoChannel = errors.New("no BYOK channel available (token restricted to BYOK only)")

// ErrRateLimited：RequestLimiter 闸门拒绝或排队超时 → StatusFromState 映射 429。
var ErrRateLimited = errors.New("rate limited")

// RateGate 是 Executor 调用的限流闸门抽象（具体实现在 relay/limiter，DI 注入避免循环依赖）。
type RateGate interface {
	AcquireRequest(rctx *RelayContext) (RateLease, error)
	AcquireAttempt(rctx *RelayContext, a Attempt) (RateLease, error)
}

// RateLease 是持有的限流名额，Release 归还（频率项 Release 为 no-op）。
type RateLease interface {
	Release()
}

// ApplyModelMapping resolves a model name through the channel's model mapping.
// If no mapping is configured or the model is not mapped, the original name is returned.
// This is shared between the legacy and native relay paths (publish stage + backend/{native,passthrough}）。
// 放在 state 包是因为它在多个 relay 子包间共享，且依赖只到 models 一层。
func ApplyModelMapping(ch *models.Channel, model string) string {
	if ch.ModelMapping == "" {
		return model
	}
	var mapping map[string]string
	if err := json.Unmarshal([]byte(ch.ModelMapping), &mapping); err != nil {
		return model
	}
	if mapped, ok := mapping[model]; ok {
		return mapped
	}
	return model
}
