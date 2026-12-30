package publish

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/agent/relay/protocolconfig"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/state"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/upstream"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/attemptproxy"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
)

// ProjectUsageEntry 把当前 rctx 投影成最终结算使用的 UsageLogEntry。
// 内部自动禁用触发事实只随最终 usage 上报，不进入 inflight 视图。
func ProjectUsageEntry(rctx *state.RelayContext) protocol.UsageLogEntry {
	return projectEntry(rctx, true)
}

// ProjectInflightEntry 把当前 rctx 投影成对外诊断使用的进行中 UsageLogEntry。
func ProjectInflightEntry(rctx *state.RelayContext) protocol.UsageLogEntry {
	return projectEntry(rctx, false)
}

// projectEntry 是 final usage 与 inflight 两个消费者共享的纯投影实现。
func projectEntry(rctx *state.RelayContext, final bool) protocol.UsageLogEntry {
	if rctx == nil || rctx.State == nil {
		return protocol.UsageLogEntry{}
	}
	e := projectBase(rctx)
	projectAgentRoute(&e, rctx)
	projectByPhase(&e, rctx, final)
	if final {
		e.ProviderDispatchKnown = true
		e.ProviderDispatched = rctx.State.Execution.LastDispatched != nil
		if last := rctx.State.Execution.LastDispatched; last != nil {
			e.ExecutionAgentID = &last.ExecutionAgentID
			e.AgentRouteID = last.AgentRouteID
			e.AgentRoutePath = string(last.AgentRoutePath)
		}
		projectAutoDisableTriggers(&e, rctx.State.AutoDisableTriggers)
		attachTraceData(&e, rctx.State.Recorder)
	}
	if rl := rctx.State.RateLimit; rl != nil {
		e.RateLimitDecision = rl.Decision
		e.RateLimitWaitMs = rl.WaitMs
		e.RateLimitReason = rl.Reason
		e.RateLimitHits = rl.Hits
	}
	return e
}

func projectAutoDisableTriggers(e *protocol.UsageLogEntry, triggers []attemptproxy.ChannelAutoDisableTrigger) {
	if e == nil || len(triggers) == 0 {
		return
	}
	seen := make(map[attemptproxy.ChannelAutoDisableTrigger]struct{}, len(triggers))
	for _, trigger := range triggers {
		if _, ok := seen[trigger]; ok {
			continue
		}
		seen[trigger] = struct{}{}
		e.AutoDisableTriggers = append(e.AutoDisableTriggers, trigger)
	}
}

func projectAgentRoute(e *protocol.UsageLogEntry, rctx *state.RelayContext) {
	execution := rctx.State.Execution
	executionAgentID := ""
	if execution.ProviderDispatched {
		executionAgentID = execution.ExecutionAgentID
	}
	e.ExecutionAgentID = &executionAgentID
	e.RouteSourceAgentID = execution.RouteSourceAgentID
	e.AgentRouteID = execution.AgentRouteID
	e.AgentRoutePath = string(execution.AgentRoutePath)
}

// projectBase 装好与 FailPhase 无关的请求级字段：身份 / 模型名 / 时长 / 客户端 IP / inbound 协议。
func projectBase(rctx *state.RelayContext) protocol.UsageLogEntry {
	e := protocol.UsageLogEntry{
		RequestID:       rctx.Input.RequestID,
		ModelName:       rctx.Input.Model,
		IsStream:        rctx.Input.IsStream,
		Duration:        int(time.Since(rctx.Input.StartTime).Milliseconds()),
		InboundProtocol: string(rctx.Input.InboundProto),
		Timestamp:       time.Now().Unix(),
	}
	if !rctx.Input.StartTime.IsZero() {
		e.StartedAt = rctx.Input.StartTime.Unix()
	}
	if rctx.Context != nil {
		e.ClientIP = rctx.Context.ClientIP()
	}
	if ui := rctx.Input.UserInfo; ui != nil {
		e.UserID = ui.UserID
		e.GroupID = ui.GroupID
		e.TokenID = ui.TokenID
		e.TokenName = ui.TokenName
	}
	return e
}

// projectByPhase 按失败阶段决定填哪些字段。CtxBuild 只填 base+error；Plan 额外补 routing_name，
// 路由解析失败时还补 routing_trace；Execute/None 走完整的 channel + token 拼装。
//
// CtxBuild / Plan 的 ErrorMessage 走 state.UserFacingErrorMessage —— 老 handler.go 每个 publishUsage
// 调用点写入的是带 model 名的完整文案（"no channel available for model gpt-4" 而非 "no channel
// available for model"），与 HTTP body 完全一致。Sentinel error 本身不带 model 名，必须靠
// state.StatusFromState 重建。
func projectByPhase(e *protocol.UsageLogEntry, rctx *state.RelayContext, final bool) {
	switch rctx.State.FailPhase {
	case state.PhaseCtxBuild:
		e.Status = 0
		if rctx.State.Err != nil {
			e.ErrorMessage = state.UserFacingErrorMessage(rctx)
		}
	case state.PhasePlan:
		// main:handler.go 502 fallback (lastErr==nil) 分支 502 fallback 路径走 buildBaseUsageLogEntry，
		// 不带 RoutingName → UsageLog.RoutingName 保持空字符串。strict parity 要求
		// ErrRoutingFallback 时跳过 RoutingName 写入，其它 Plan 阶段失败照写。
		if !errors.Is(rctx.State.Err, state.ErrRoutingFallback) {
			e.RoutingName = rctx.State.Plan.RoutingName
		}
		if errors.Is(rctx.State.Err, state.ErrNoRoutableModel) && len(rctx.State.Plan.Trace) > 0 {
			data, _ := json.Marshal(map[string]string{
				"routing_trace": strings.Join(rctx.State.Plan.Trace, " > "),
			})
			e.Other = string(data)
		}
		e.Status = 0
		if rctx.State.Err != nil {
			e.ErrorMessage = state.UserFacingErrorMessage(rctx)
		}
	case state.PhaseExecute, state.PhaseNone:
		projectExecution(e, rctx, final)
	}
}

// projectExecution 在 attempt 选定后拼 channel / token / outbound 协议等字段。
// Used.Channel 为 nil 时（execute 阶段尚未挑出任何 channel）只能填 base，余下字段保留零值。
//
// 纯投影：不含 affinity 记录。affinity 是 publish 专属副作用，由 Publisher.recordAffinity
// 在 Publish 内 ProjectUsageEntry 之后单独执行（顺序保持不变）。
func projectExecution(e *protocol.UsageLogEntry, rctx *state.RelayContext, final bool) {
	exec := rctx.State.Execution
	u := exec.Used
	out := exec.Outcome
	last := exec.LastDispatched
	if final && last != nil {
		u, out = last.Attempt, last.Result
	}
	if u.Channel == nil {
		// 即便 channel 没敲定也得把 Status / ErrorMessage 标对。
		if exec.Err != nil {
			e.Status = 0
			e.ErrorMessage = exec.Err.Error()
		}
		return
	}

	rules := upstream.ChannelOverrideRulesFor(u.Channel)
	override := upstream.ResolveOverride(rules, u.RealModel)

	// Source-based ID routing (BYOK Task 14):
	//   admin   → e.ChannelID = u.SourceID; e.OwnerType = "admin"
	//   private → e.PrivateChannelID = u.SourceID; e.ChannelID = 0; e.OwnerType = "private"
	// Zero/unknown Source falls back to admin path with Channel.ID for defensive compatibility
	// (any pre-Task-12 callsite that hasn't been updated would have Source="" and still work).
	switch u.Source {
	case state.SourcePrivate:
		e.PrivateChannelID = u.SourceID
		e.ChannelID = 0
		e.OwnerType = "private"
	default:
		// SourceAdmin or "" (zero value)
		if u.SourceID != 0 {
			e.ChannelID = u.SourceID
		} else {
			e.ChannelID = u.Channel.ID
		}
		e.OwnerType = "admin"
		e.PriceRatio = u.Channel.PriceRatio // 公共 channel 才快照倍率;private 分支不填,保持零值 0
		e.Free = u.Channel.Free             // 免费渠道标记快照;private 分支不填,保持 false
	}
	e.ModelName = u.RealModel
	e.RoutingName = rctx.State.Plan.RoutingName

	e.UpstreamModel = out.UpstreamModel
	if e.UpstreamModel == "" {
		e.UpstreamModel = state.ApplyModelMapping(u.Channel, u.RealModel)
	}
	// Token / cache / first-response 字段策略，1:1 对齐 main:handler.go：
	//   - 成功 (Err=nil)：成功路径 struct literal 含完整字段
	//     PromptTokens / CompletionTokens / CacheReadTokens / CacheWriteTokens /
	//     FirstResponseMs / TokenSource。
	//   - 失败 + Written=true（mid-stream fail 分支）：用户已收到部分 token，
	//     **只写 PromptTokens / CompletionTokens / TokenSource**——老 struct literal
	//     里没列 CacheReadTokens / CacheWriteTokens / FirstResponseMs，保持零值。
	//   - 失败 + Written=false：final fallback 分支，三类 token 字段都不写。
	switch {
	case final && last != nil:
		e.PromptTokens = out.PromptTokens
		e.CompletionTokens = out.CompletionTokens
		e.CacheReadTokens = out.CacheReadTokens
		e.CacheWriteTokens = out.CacheWriteTokens
		e.TokenSource = out.TokenSource
		if exec.Err == nil && rctx.State.FirstResponse != nil {
			e.FirstResponseMs = rctx.State.FirstResponse.Milliseconds()
		}
	case exec.Err == nil:
		e.PromptTokens = out.PromptTokens
		e.CompletionTokens = out.CompletionTokens
		e.CacheReadTokens = out.CacheReadTokens
		e.CacheWriteTokens = out.CacheWriteTokens
		e.TokenSource = out.TokenSource
		if rctx.State.FirstResponse != nil {
			e.FirstResponseMs = rctx.State.FirstResponse.Milliseconds()
		}
	case out.Written:
		// 老 handler.go mid-stream fail 分支只写 prompt / completion / token_source。
		e.PromptTokens = out.PromptTokens
		e.CompletionTokens = out.CompletionTokens
		e.TokenSource = out.TokenSource
		// CacheReadTokens / CacheWriteTokens / FirstResponseMs 保持零值——
		// 复刻老 struct literal 没列这三个字段的行为。
	}
	e.UseLegacy = u.Mode == state.ModeLegacy
	e.Other = buildOtherJSON(u.Channel, u.Mode, rctx.State.Plan.Trace)
	e.OutboundProtocol = string(protocolconfig.NegotiateOutboundProtocol(
		rctx.Input.InboundProto,
		u.Channel.Type,
		u.Channel.SupportedAPITypes,
		u.Channel.Endpoints,
		override,
	))

	if exec.Err != nil {
		e.Status = 0
		e.ErrorMessage = exec.Err.Error()
	} else {
		e.Status = 1
	}
	e.FallbackChain = exec.History
}

// buildOtherJSON 把 channel 类型 / 名字 / passthrough 开关 / routing trace 序列化进
// UsageLogEntry.Other 字段。routingTrace 由 routing resolver 产生（spec §3.5），
// 仅在 routing 命中时填。
func buildOtherJSON(ch *models.Channel, mode state.RelayMode, routingTrace []string) string {
	m := map[string]any{
		"relay_mode":          string(mode),
		"channel_type":        ch.Type,
		"channel_name":        ch.Name,
		"passthrough_enabled": ch.PassthroughEnabled,
	}
	if len(routingTrace) > 0 {
		m["routing_trace"] = strings.Join(routingTrace, " > ")
	}
	data, _ := json.Marshal(m)
	return string(data)
}
