package backend

import (
	"fmt"

	"github.com/VaalaCat/ai-gateway/internal/agent/relay/backend/legacy"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/backend/native"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/backend/passthrough"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/state"
	"github.com/VaalaCat/ai-gateway/internal/agent/relay/upstream"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/llmkit"
)

// Dispatcher 按 Attempt.Mode 选择后端执行，并在结果上叠加统一的 token 计数调和。
// 等价老 Handler 主循环里 useLegacy/shouldPassthrough 三分支 + reconcileUsage 的组合，
// 但策略表化了路径选择，把 mode→backend 的扩展点从 if/else 解耦。
//
// Backends 字段导出方便测试构造，生产链路统一走 NewDispatcher。
type Dispatcher struct {
	Backends map[state.RelayMode]Backend
}

// NewDispatcher 注册 3 个内置 backend 并把 agent 注入到所有 backend。
// agent 允许为 nil（测试场景），backend 内部各 Getter 会做 nil 守卫。
func NewDispatcher(agent app.AgentApplication) *Dispatcher {
	codec := llmkit.NewCodec()
	client := llmkit.NewClient(llmkit.ClientOptions{Codec: codec})
	return &Dispatcher{
		Backends: map[state.RelayMode]Backend{
			state.ModeNative:      &native.Backend{Agent: agent, Codec: codec, Client: client},
			state.ModeLegacy:      &legacy.Backend{Agent: agent},
			state.ModePassthrough: &passthrough.Backend{Agent: agent},
		},
	}
}

// Dispatch 单次 attempt 派发：按 mode 取 backend 执行 → 用 FinalizeTokenCounts 调和 token。
// 未注册的 mode 返回带 error 的零值结果，绝不 panic。
func (d *Dispatcher) Dispatch(rctx *state.RelayContext, a state.Attempt) state.AttemptResult {
	backend, ok := d.Backends[a.Mode]
	if !ok {
		return state.AttemptResult{Err: fmt.Errorf("no backend for mode %q", string(a.Mode))}
	}
	raw := backend.Relay(rctx, a)
	// 1. 失败的尝试只保留上游报告的计数，不估算缺失用量。
	if raw.Err != nil {
		raw.TokenSource = string(upstream.TokenSourceNone)
		if raw.PromptTokens != 0 || raw.CompletionTokens != 0 || raw.CacheReadTokens != 0 || raw.CacheWriteTokens != 0 {
			raw.TokenSource = string(upstream.TokenSourceProvider)
		}
		return raw
	}
	// 2. 成功时，缓存占满输入就保留非缓存桶的零值，仅继续估算缺失的输出。
	estimateBody := rctx.Input.Body
	cacheReported := raw.CacheReadTokens > 0 || raw.CacheWriteTokens > 0
	if raw.PromptTokens == 0 && cacheReported {
		estimateBody = nil
	}
	final := upstream.FinalizeTokenCounts(estimateBody, raw.PromptTokens, raw.CompletionTokens, raw.ResponseText, a.RealModel)
	if final.Source == upstream.TokenSourceNone && cacheReported {
		final.Source = upstream.TokenSourceProvider
	}
	raw.PromptTokens = final.PromptTokens
	raw.CompletionTokens = final.CompletionTokens
	raw.TokenSource = string(final.Source)
	return raw
}
