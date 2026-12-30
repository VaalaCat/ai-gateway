package plan

import (
	"go.uber.org/zap"

	"github.com/VaalaCat/ai-gateway/internal/agent/relay/affinity"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/executionmode"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/state"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/utils"
	"github.com/VaalaCat/llmkit"
)

// Solver 求解整次请求的 AttemptPlan，写入 rctx.State.Plan。
// Handler 的 Relay() 在 ctxbuild 阶段后调用 Solver.Solve(rctx) 一次性铺开
// model 链 × channel × mode 三维组合，Executor 后续按 Attempts 顺序遍历重试。
type Solver interface {
	Solve(rctx *state.RelayContext) error
}

// defaultSolver 把 ChainBuilder / ChannelPool / ChannelSorter / ModePicker 四个子组件
// 装配成"一次性算出完整 AttemptPlan"的求解器。
//
// 每次 attempt 重新 Resolve + 选 channel + 算 mode 的状态全部展开成
// AttemptPlan.Attempts，按 RetryMax 截断；Executor 只需顺序遍历，不再回头解析 routing。
type defaultSolver struct {
	ChainBuilder ModelChainBuilder
	Pool         ChannelPool
	Sorter       ChannelSorter
	Picker       ModePicker
	Affinity     *affinity.Engine  // 可为 nil：nil 时不做粘性重排
	Filters      []CandidateFilter // 候选裁剪流水线（如 quota 闸门）；空时透明放行
}

// NewSolver 用生产默认实现装配 Solver。
// aff 可为 nil（nil 时不做粘性重排）。
func NewSolver(aff *affinity.Engine) Solver {
	return &defaultSolver{
		ChainBuilder: routingChainBuilder{},
		Pool:         newDefaultChannelPool(),
		Sorter:       priorityWeightedSorter{},
		Picker:       defaultModePicker{},
		Affinity:     aff,
		Filters:      defaultCandidateFilters(),
	}
}

// Solve 求解整个 attempt 计划，写到 rctx.State.Plan：
//
//  1. ChainBuilder 解出 realModel 链；空链 → ErrNoRoutableModel；
//  2. 读 RetryMax 当 attempt 总预算；budget <= 0 → ErrRoutingFallback
//     （★ B-C1：对齐 main `for attemptsLeft > 0` 跳过整个主循环 → 502 fallback 分支
//     行为，旧 HEAD 返 ErrNoChannelAvailable 会被映射到 404，错位）；
//  3. 逐 realModel：先过二次白名单（modelAllowedByWhitelist 值语义，nil ui 视为放行），
//     再用 ChannelPool 取候选 → Sorter 排序 → 每个 channel 调 ModePicker 算 Mode；
//  4. Attempts 装到 budget 上限即提前返回；最终为空 → ErrNoChannelAvailable。
//
// routing 链解析 + RetryMax 预算 + 白名单 + channel 候选选择 + ModePicker
// 一次铺开，而非边算边重试。
func (s *defaultSolver) Solve(rctx *state.RelayContext) error {
	chain := s.ChainBuilder.Build(rctx)
	// trace 非空（命中过 routing）时 emit 一条 Info 日志，
	// 字段：request_model / real_model（链头）/ user_id / trace。
	if len(chain.Trace) > 0 {
		if logger := rctx.Agent.GetLogger(); logger != nil {
			realModel := ""
			if len(chain.Models) > 0 {
				realModel = chain.Models[0]
			}
			userID := uint(0)
			if ui := rctx.Input.UserInfo; ui != nil {
				userID = ui.UserID
			}
			logger.Info("routing resolved",
				zap.String("request_model", rctx.Input.Model),
				zap.String("real_model", realModel),
				zap.Uint("user_id", userID),
				zap.Strings("trace", chain.Trace),
			)
		}
	}
	plan := &rctx.State.Plan
	plan.RoutingName = chain.RoutingName
	plan.Trace = chain.Trace
	if len(chain.Models) == 0 {
		return state.ErrNoRoutableModel
	}

	store := rctx.Agent.GetCache()
	budget := store.Settings().RetryMaxChannels
	if budget <= 0 {
		// ★ B-C1 行为修复：原返 state.ErrNoChannelAvailable → 404 + "no channel available for model X"。
		//   main `for attemptsLeft > 0 { ... }` 在 attemptsLeft<=0 时整段跳过主循环 →
		//   handler.go:553 else 分支 → 502 + consts.ErrNoChannelAvailable。
		//   修：返 state.ErrRoutingFallback → state.StatusFromState 映射 502 + "no available channels"。
		return state.ErrRoutingFallback
	}

	whitelistBlockedAny := false
	quotaBlockedAny := false
	byokOnlyBlockedAny := false
	// 1. 收集通过白名单的现有候选，再为整条模型链批量取额度。
	fctx := &FilterContext{Rctx: rctx, Store: store, StartedAt: rctx.Input.StartTime}
	owners := modelBudgetRequest(rctx.Input.UserInfo, fctx.StartedAt).QuotaOwners()
	type modelCandidates struct {
		model      string
		candidates []ScoredCandidate
	}
	var batches []modelCandidates
	for _, realModel := range chain.Models {
		if !s.allowedByWhitelist(realModel, rctx.Input.UserInfo) {
			whitelistBlockedAny = true
			continue
		}
		cands := s.Pool.Available(rctx, realModel)
		cands = excludeExpiredChannels(cands, fctx.StartedAt)
		if rctx.Input.InboundProto == llmkit.ProtocolGemini {
			// 1. 原生 Gemini 只保留同协议、非 legacy 的候选。
			kept := make([]ScoredCandidate, 0, len(cands))
			for _, candidate := range cands {
				if executionmode.SupportsGeminiPassthrough(candidate.Channel, realModel) {
					kept = append(kept, candidate)
				}
			}
			cands = kept
		}
		if len(cands) == 0 {
			continue
		}
		owners = appendCandidateBudgetOwners(owners, cands, rctx.Input.UserInfo)
		batches = append(batches, modelCandidates{realModel, cands})
	}
	if reader, ok := store.(app.BudgetReader); ok && len(batches) != 0 && len(owners) != 0 {
		fctx.Budget = reader.GetBudget(fctx.requestContext(), owners, fctx.StartedAt)
	}
	// 2. 复用本次取数结果，按模型链组装尝试计划。
	for _, batch := range batches {
		realModel, cands := batch.model, batch.candidates
		fctx.RealModel = realModel
		var dropCode DropCode
		cands, dropCode = runFilters(fctx, cands, s.Filters)
		if dropCode == DropInsufficientQuota {
			quotaBlockedAny = true
		}
		if dropCode == DropBYOKOnly {
			byokOnlyBlockedAny = true
		}
		if len(cands) == 0 {
			continue
		}
		ordered := s.applyAffinity(rctx, realModel, s.Sorter.Sort(cands))
		for _, sc := range ordered {
			plan.Attempts = append(plan.Attempts, state.Attempt{
				Channel:    sc.Channel,
				RealModel:  realModel,
				Mode:       s.Picker.Pick(sc.Channel, realModel, rctx.Input.InboundProto, rctx.Input.ToolCalls),
				Source:     sc.Source,
				SourceID:   sc.SourceID,
				ByAffinity: sc.ByAffinity,
			})
			if len(plan.Attempts) >= budget {
				return nil
			}
		}
	}

	if len(plan.Attempts) == 0 {
		// quota 闸门拦截优先级最高：只要任一 realModel 因余额不足把付费候选收空，
		// 返回 402（state.ErrInsufficientQuota），盖过 403 白名单 / 404 无 channel。
		if quotaBlockedAny {
			return state.ErrInsufficientQuota
		}
		if byokOnlyBlockedAny {
			return state.ErrBYOKOnlyNoChannel
		}
		// 非 routing 路径 + 模型被白名单拦 → "model not allowed: <name>"。
		// 仅在没有 RoutingName（顶层未走 routing）且整条链都被白名单拦的情况下生效。
		if chain.RoutingName == "" && whitelistBlockedAny {
			return state.ErrModelNotAllowed
		}
		// routing 路径走完整条链 (chain.Models 非空) 但每个 member 都因"无 channel /
		// 白名单 / forcedID 错过"被跳过 → 502 + consts.ErrNoChannelAvailable
		// ("no available channels") 兜底分支。
		// 非 routing 路径（RoutingName == ""）保持 inner-loop 行为：404 +
		// "no channel available for model X"，由 ErrNoChannelAvailable 触发。
		if chain.RoutingName != "" {
			return state.ErrRoutingFallback
		}
		return state.ErrNoChannelAvailable
	}
	return nil
}

// allowedByWhitelist 包裹 modelAllowedByWhitelist 的 nil 边界。
// modelAllowedByWhitelist 接收 UserInfo 值——若 ui 为 nil 不能直接解引用。
// nil 语义：没有 UserInfo 视为"无白名单限制"，放行。
func (s *defaultSolver) allowedByWhitelist(model string, ui *app.UserInfo) bool {
	if ui == nil {
		return true
	}
	return modelAllowedByWhitelist(model, *ui)
}

// modelAllowedByWhitelist 检查 model 是否通过 token + user_group 的 allowed_models 双重白名单。
// 空白名单视作"不限"，与原 handler.go 主循环 modelAllowedByWhitelist 行为 1:1 对齐。
func modelAllowedByWhitelist(model string, ui app.UserInfo) bool {
	if len(ui.TokenModels) > 0 && !utils.ModelMatches(model, ui.TokenModels) {
		return false
	}
	if len(ui.GroupModels) > 0 && !utils.ModelMatches(model, ui.GroupModels) {
		return false
	}
	return true
}

// applyAffinity 命中粘性记录时,按命中候选渠道的每渠道覆盖决定是否置顶。
// 不再前置全局闸门(支撑"全局关+渠道强制参与");命中候选强制不参与时 Forget 自愈并当作 None。
func (s *defaultSolver) applyAffinity(rctx *state.RelayContext, realModel string, ordered []ScoredCandidate) []ScoredCandidate {
	if s.Affinity == nil || rctx.Input.UserInfo == nil {
		return ordered
	}
	uid := rctx.Input.UserInfo.UserID
	if uid == 0 {
		return ordered
	}
	key := affinity.BuildKey(
		rctx.Input.AffinityIdentity,
		uid,
		rctx.Input.UserInfo.TokenID,
		realModel,
	)
	entry, ok := s.Affinity.Lookup(key)
	if !ok {
		return ordered
	}
	for i := range ordered {
		if ordered[i].Source != entry.Source || ordered[i].SourceID != entry.SourceID {
			continue
		}
		// 命中候选:按该渠道覆盖解析是否参与。
		ovr := ordered[i].Channel.Affinity.Data()
		if !s.Affinity.Decide(affinity.Subject{UserID: uid, RealModel: realModel, ChannelEnabled: ovr.Enabled}).Apply {
			// 强制不参与:剔除陈旧记录自愈,当作无记录(None),不设 HadAffinityEntry。
			s.Affinity.Forget(key)
			return ordered
		}
		rctx.State.Plan.HadAffinityEntry = true
		out := make([]ScoredCandidate, 0, len(ordered))
		picked := ordered[i]
		picked.ByAffinity = true
		out = append(out, picked)
		for j := range ordered {
			if j != i {
				out = append(out, ordered[j])
			}
		}
		return out
	}
	// 记录存在但渠道被过滤/不在候选:维持 Fallback。
	rctx.State.Plan.HadAffinityEntry = true
	return ordered
}
