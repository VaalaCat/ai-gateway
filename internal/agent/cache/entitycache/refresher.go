package entitycache

import (
	"context"
	"errors"

	"github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/retrypolicy"

	"github.com/VaalaCat/ai-gateway/internal/pkg/utils"
)

// Refresher 在后台韧性地把 key 拉回来,不持有任何缓存引用——只通过 handler 回调结果。
// 同 key 同时只有一次刷新在跑(去重)。失败带 failsafe 退避重试;ErrNotFound 不重试。
type Refresher[K comparable, V any] struct {
	load      Loader[K, V]
	cfg       func() RefreshConfig
	inflight  utils.SyncMap[K, struct{}]
	lifecycle *Lifecycle
}

// NewRefresher 构造。load 与 cfg 必须非 nil。
func NewRefresher[K comparable, V any](load Loader[K, V], cfg func() RefreshConfig) *Refresher[K, V] {
	return NewRefresherWithLifecycle(load, cfg, NewLifecycle())
}

func NewRefresherWithLifecycle[K comparable, V any](load Loader[K, V], cfg func() RefreshConfig, lifecycle *Lifecycle) *Refresher[K, V] {
	return &Refresher[K, V]{load: load, cfg: cfg, lifecycle: lifecycle}
}

// TriggerRefresh 异步触发一次刷新;同 key 已在刷新则直接返回(去重),不重复打远端。
// 完成后回调 (outcome, value):RefreshOK 时 value 为新值,否则为零值。
// in-flight 标记一直持有到 handler 回调返回:同 key 的并发触发在整个
// load + handler 期间被丢弃(去重窗口覆盖全程,设计如此)。
func (r *Refresher[K, V]) TriggerRefresh(key K, handler func(RefreshOutcome, V)) {
	r.tryRefresh(key, handler)
}

func (r *Refresher[K, V]) tryRefresh(key K, handler func(RefreshOutcome, V)) bool {
	if _, busy := r.inflight.LoadOrStore(key, struct{}{}); busy {
		return false
	}
	if !r.lifecycle.GoRefresh(func(ctx context.Context) {
		defer r.inflight.Delete(key)
		delivered := false
		defer func() {
			// 1. 加载中止时按不可用结算本轮刷新。
			if recover() != nil && !delivered {
				var zero V
				handler(RefreshUnavailable, zero)
			}
		}()
		o, v := r.runOnce(ctx, key)
		delivered = true
		handler(o, v)
	}) {
		r.inflight.Delete(key)
		return false
	}
	return true
}

// runOnce 同步执行一次带重试的刷新,返回三态结果。
func (r *Refresher[K, V]) runOnce(parent context.Context, key K) (RefreshOutcome, V) {
	cfg := r.cfg()
	b := retrypolicy.NewBuilder[V]().
		WithMaxRetries(cfg.RefreshMaxRetries).
		AbortIf(func(_ V, err error) bool { return errors.Is(err, ErrNotFound) }). // 定论不重试
		ReturnLastFailure()
	if cfg.RefreshBackoffBase > 0 && cfg.RefreshBackoffMax > 0 {
		b = b.WithBackoff(cfg.RefreshBackoffBase, cfg.RefreshBackoffMax)
	}
	retry := b.Build()

	v, err := failsafe.With[V](retry).WithContext(parent).Get(func() (V, error) {
		ctx, cancel := context.WithTimeout(parent, cfg.RefreshTimeout)
		defer cancel()
		return r.load.Load(ctx, key)
	})

	switch {
	case err == nil:
		return RefreshOK, v
	case errors.Is(err, ErrNotFound):
		var zero V
		return RefreshGone, zero
	default:
		var zero V
		return RefreshUnavailable, zero
	}
}
