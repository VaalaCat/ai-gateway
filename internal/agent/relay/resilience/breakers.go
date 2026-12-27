package resilience

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/failsafe-go/failsafe-go/circuitbreaker"

	"github.com/VaalaCat/ai-gateway/internal/agent/relay/state"
	"github.com/VaalaCat/ai-gateway/internal/pkg/utils"
)

// idleTTL 是 breaker 空闲多久后可被 sweep 淘汰。channel 数量本身有界,
// 这里只防"删除 channel 后 breaker 泄漏"。
const idleTTL = time.Hour

// maxBreakers 软上限:超过即在 Get 时按 idleTTL sweep 一次(对齐 affinity.maxEntries 思路)。
const maxBreakers = 10000

type breakerEntry struct {
	cb     circuitbreaker.CircuitBreaker[state.AttemptResult]
	config Config
	exp    atomic.Int64 // unix nano,访问时续期
}

// BreakerKey 唯一标识一个熔断器。必须带 Source:admin 的 Channel.ID 与 BYOK
// private 的 PrivateChannel.ID 是两套独立自增空间,只用 ID 会让同号的 admin /
// private 渠道串用同一个熔断器(跨租户互相熔断)。
type BreakerKey struct {
	Source state.ChannelSource
	ID     uint
	Model  string // 空字符串表示整条渠道
}

// Registry 保存进程内各渠道和真实模型的熔断器。
type Registry struct {
	mu sync.Mutex
	m  utils.SyncMap[BreakerKey, *breakerEntry]
}

func NewRegistry() *Registry { return &Registry{} }

type RuntimeRegistries struct {
	Breakers *Registry
	AutoBan  *AutoBanTracker
}

func NewRuntimeRegistries() *RuntimeRegistries {
	return &RuntimeRegistries{Breakers: NewRegistry(), AutoBan: NewAutoBanTracker()}
}

// Get 取(或按 cfg 首次创建)key 对应的 breaker,并续期。
func (r *Registry) Get(key BreakerKey, cfg Config) circuitbreaker.CircuitBreaker[state.AttemptResult] {
	if r.Len() >= maxBreakers {
		r.sweep(time.Now())
	}
	now := time.Now().UnixNano()
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.m.Load(key); ok {
		if e.config == cfg {
			e.exp.Store(now + int64(idleTTL))
			return e.cb
		}
	}
	e := &breakerEntry{cb: buildBreaker(cfg, key.Model != ""), config: cfg}
	e.exp.Store(now + int64(idleTTL))
	r.m.Store(key, e)
	return e.cb
}

func (r *Registry) Len() int { return r.m.Len() }

func (r *Registry) Delete(key BreakerKey) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.m.Delete(key)
	r.mu.Unlock()
}

// DeleteChannel 删除渠道及其全部模型的熔断器。
func (r *Registry) DeleteChannel(source state.ChannelSource, channelID uint) {
	if r == nil {
		return
	}
	// 1. 查找并删除该渠道的所有键。
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m.Range(func(key BreakerKey, _ *breakerEntry) bool {
		if key.Source == source && key.ID == channelID {
			r.m.Delete(key)
		}
		return true
	})
}

// sweep 删除已过 idleTTL 的 entry。Range 回调内重新 Load 防误删刚续期的。
func (r *Registry) sweep(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cutoff := now.UnixNano()
	r.m.Range(func(k BreakerKey, _ *breakerEntry) bool {
		if cur, ok := r.m.Load(k); ok && cur.exp.Load() <= cutoff {
			r.m.Delete(k)
		}
		return true
	})
}

func buildBreaker(cfg Config, forModel bool) circuitbreaker.CircuitBreaker[state.AttemptResult] {
	builder := circuitbreaker.NewBuilder[state.AttemptResult]().
		WithFailureThreshold(uint(cfg.BreakerThreshold)).
		WithDelay(time.Duration(cfg.BreakerCooldownMs) * time.Millisecond).
		HandleIf(func(r state.AttemptResult, _ error) bool {
			decision := Classify(r)
			return decision.CountToBreaker && decision.modelFailure == forModel
		})
	if cfg.HalfOpenPermitLimit > 0 {
		builder.WithSuccessThresholdRatio(1, uint(cfg.HalfOpenPermitLimit))
	}
	return builder.Build()
}
