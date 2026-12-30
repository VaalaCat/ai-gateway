package cache

import (
	"container/list"
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
)

const budgetRefreshAfter = time.Minute
const budgetRetryAfter = time.Second

type budgetCache struct {
	mu        sync.Mutex
	capacity  int
	now       func() time.Time
	lru       list.List
	entries   map[billing.QuotaOwner]*list.Element
	usages    map[billing.QuotaUsageKey]billing.QuotaUsage
	usageKeys map[uint]billing.QuotaUsageKey
	flights   map[billing.QuotaOwner]chan struct{}
	session   *ControlSession
	revision  uint64
}

type budgetEntry struct {
	owner    billing.QuotaOwner
	sources  []billing.FundingSource
	limits   []billing.Quota
	loadedAt time.Time
	retryAt  time.Time
	invalid  bool
}

func newBudgetCache(capacity int) *budgetCache {
	return &budgetCache{capacity: capacity, now: time.Now, entries: make(map[billing.QuotaOwner]*list.Element),
		usages: make(map[billing.QuotaUsageKey]billing.QuotaUsage), usageKeys: make(map[uint]billing.QuotaUsageKey),
		flights: make(map[billing.QuotaOwner]chan struct{})}
}

// GetBudget 批量读取一次请求需要的额度。热数据即使过期也不等待刷新。
func (s *Store) GetBudget(ctx context.Context, owners []billing.QuotaOwner, at time.Time) protocol.BudgetData {
	if s == nil || s.budget == nil || len(owners) == 0 {
		return protocol.BudgetData{}
	}
	b := s.budget
	b.mu.Lock()
	now := b.now()
	data := protocol.BudgetData{Owners: make([]billing.QuotaOwner, 0, len(owners))}
	var cold, stale []billing.QuotaOwner
	var waits []chan struct{}
	var seen map[billing.QuotaOwner]bool
	if len(owners) > 1 {
		seen = make(map[billing.QuotaOwner]bool, len(owners))
	}
	// 1. 汇总本次所需数据，将缺失和后台刷新分别合并。
	for _, owner := range owners {
		if owner.OwnerID == 0 || seen[owner] {
			continue
		}
		if seen != nil {
			seen[owner] = true
		}
		entry := b.appendOwner(&data, owner, at)
		if b.session == nil || (entry != nil && now.Before(entry.retryAt)) {
			continue
		}
		if flight := b.flights[owner]; flight != nil {
			if entry == nil && !slices.Contains(waits, flight) {
				waits = append(waits, flight)
			}
			continue
		}
		if entry == nil {
			cold = append(cold, owner)
			continue
		}
		if entry.loadedAt.IsZero() || entry.invalid || now.Sub(entry.loadedAt) >= budgetRefreshAfter || entry.periodChanged(now) {
			stale = append(stale, owner)
		}
	}
	if len(cold) != 0 {
		// 同次冷查也可补齐陈旧对象，不另外增加一批 RPC。
		waits = append(waits, s.startBudgetFetchLocked(append(cold, stale...), false))
	} else if len(stale) != 0 {
		s.startBudgetFetchLocked(stale, true)
	}
	b.mu.Unlock()
	// 2. 只等待真正冷缺失；同批候选复用返回结果。
	for _, wait := range waits {
		select {
		case <-wait:
		case <-ctx.Done():
			return data
		}
	}
	if len(waits) != 0 {
		b.mu.Lock()
		missing := data.Unavailable
		data.Unavailable = nil
		for _, owner := range missing {
			b.appendOwner(&data, owner, at)
		}
		b.mu.Unlock()
	}
	return data
}

func (b *budgetCache) appendOwner(data *protocol.BudgetData, owner billing.QuotaOwner, at time.Time) *budgetEntry {
	e := b.entries[owner]
	if e == nil {
		data.Unavailable = append(data.Unavailable, owner)
		return nil
	}
	b.lru.MoveToFront(e)
	entry := e.Value.(*budgetEntry)
	if entry.loadedAt.IsZero() {
		data.Unavailable = append(data.Unavailable, owner)
		return entry
	}
	data.Owners = append(data.Owners, owner)
	data.Limits = append(data.Limits, entry.limits...)
	for _, source := range entry.sources {
		source.Quotas = slices.Clone(source.Quotas)
		data.Sources = append(data.Sources, source)
	}
	for quota := range entry.quotas() {
		key := billing.QuotaUsageKey{QuotaID: quota.ID, PeriodStart: quota.Period.StartAt(at)}
		if usage, ok := b.usages[key]; ok && usage.Used != 0 {
			data.Usages = append(data.Usages, usage)
		}
	}
	return entry
}

func (e *budgetEntry) quotas() func(func(billing.Quota) bool) {
	return func(yield func(billing.Quota) bool) {
		for _, quota := range e.limits {
			if !yield(quota) {
				return
			}
		}
		for _, source := range e.sources {
			for _, quota := range source.Quotas {
				if !yield(quota) {
					return
				}
			}
		}
	}
}

func (e *budgetEntry) periodChanged(now time.Time) bool {
	for quota := range e.quotas() {
		if quota.Period.StartAt(now) != quota.Period.StartAt(e.loadedAt) {
			return true
		}
	}
	return false
}

// startBudgetFetchLocked 使用缓存生命周期运行批量读取，同一对象只加入一次。
func (s *Store) startBudgetFetchLocked(owners []billing.QuotaOwner, background bool) chan struct{} {
	b := s.budget
	done := make(chan struct{})
	session, revision := b.session, b.revision
	for _, owner := range owners {
		b.flights[owner] = done
	}
	start := s.cacheLifecycle.GoLoad
	if background {
		start = s.cacheLifecycle.GoRefresh
	}
	if !start(func(ctx context.Context) {
		// 1. 分批遵守单条 RPC 上限，并共用一次冷取数时限。
		ctx, cancel := context.WithTimeout(ctx, time.Duration(s.Settings().CacheLoadTimeoutMs)*time.Millisecond)
		defer cancel()
		stop := context.AfterFunc(session.ctx, cancel)
		defer stop()
		for batch := range slices.Chunk(owners, protocol.FetchBudgetMaxOwners) {
			at := b.now()
			raw, err := session.client.Call(ctx, consts.RPCSyncFetchBudget, protocol.FetchBudgetRequest{Owners: batch})
			var data protocol.BudgetData
			if err == nil {
				err = json.Unmarshal(raw, &data)
			}
			if err != nil || (len(data.Owners) == 0 && len(data.Unavailable) == 0) {
				data = protocol.BudgetData{Unavailable: batch}
			}
			b.mu.Lock()
			if b.session == session && b.revision == revision {
				b.apply(data, at)
			}
			b.mu.Unlock()
			if ctx.Err() != nil {
				break
			}
		}
		b.mu.Lock()
		b.finishFetch(owners, done)
		b.mu.Unlock()
	}) {
		b.finishFetch(owners, done)
	}
	return done
}

func (b *budgetCache) finishFetch(owners []billing.QuotaOwner, done chan struct{}) {
	for _, owner := range owners {
		if b.flights[owner] == done {
			delete(b.flights, owner)
		}
	}
	close(done)
}

func (s *Store) setBudgetSession(session *ControlSession) {
	if s.budget == nil {
		return
	}
	b := s.budget
	b.mu.Lock()
	b.session = session
	b.revision++
	clear(b.flights)
	b.mu.Unlock()
}

// budgetSideReceiver 记录附带查询开始时的控制会话和配置版本。
func (s *Store) budgetSideReceiver() func(protocol.BudgetData) {
	b := s.budget
	b.mu.Lock()
	revision, started := b.revision, b.now()
	b.mu.Unlock()
	return func(data protocol.BudgetData) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.revision == revision {
			b.apply(data, started)
		}
	}
}

// ApplyBudget 缓存规则与周期累计值；未知对象保留已有规则。
func (s *Store) ApplyBudget(data protocol.BudgetData) {
	// 1. 更新计费缓存。
	if s == nil || s.budget == nil {
		return
	}
	s.budgetSideReceiver()(data)
}

func (b *budgetCache) entry(owner billing.QuotaOwner) *budgetEntry {
	if node := b.entries[owner]; node != nil {
		b.lru.MoveToFront(node)
		return node.Value.(*budgetEntry)
	}
	entry := &budgetEntry{owner: owner}
	b.entries[owner] = b.lru.PushFront(entry)
	if len(b.entries) > b.capacity {
		node := b.lru.Back()
		old := node.Value.(*budgetEntry)
		b.lru.Remove(node)
		delete(b.entries, old.owner)
		for quota := range old.quotas() {
			b.removeUsage(quota.ID)
		}
	}
	return entry
}

func (b *budgetCache) removeUsage(id uint) {
	if key, ok := b.usageKeys[id]; ok {
		delete(b.usages, key)
		delete(b.usageKeys, id)
	}
}

func (b *budgetCache) apply(data protocol.BudgetData, at time.Time) {
	// 1. 按对象拆分已确认的规则与资金来源。
	limits := make(map[billing.QuotaOwner][]billing.Quota)
	sources := make(map[uint][]billing.FundingSource)
	for _, quota := range data.Limits {
		owner := billing.QuotaOwner{OwnerType: quota.OwnerType, OwnerID: quota.OwnerID}
		limits[owner] = append(limits[owner], quota)
	}
	for _, source := range data.Sources {
		source.Quotas = slices.Clone(source.Quotas)
		sources[source.UserID] = append(sources[source.UserID], source)
	}
	rows := make(map[billing.QuotaUsageKey]billing.QuotaUsage, len(data.Usages))
	for _, row := range data.Usages {
		rows[billing.QuotaUsageKey{QuotaID: row.QuotaID, PeriodStart: row.PeriodStart}] = row
	}
	for _, owner := range data.Owners {
		e := b.entry(owner)
		if at.Before(e.loadedAt) {
			continue
		}
		next := budgetEntry{owner: owner, loadedAt: at, limits: limits[owner]}
		if owner.OwnerType == billing.OwnerUser {
			next.sources = sources[owner.OwnerID]
		}
		retained := make(map[uint]bool)
		for quota := range next.quotas() {
			retained[quota.ID] = true
			key := billing.QuotaUsageKey{QuotaID: quota.ID, PeriodStart: quota.Period.StartAt(at)}
			row, ok := rows[key]
			if !ok {
				row = billing.QuotaUsage{QuotaID: quota.ID, PeriodStart: key.PeriodStart, Metric: quota.Metric}
			}
			current, hasCurrent := b.usageKeys[quota.ID]
			// Master 主动查询可以下调用量；定向累计通知仍只增加同周期用量。
			if !hasCurrent || current.PeriodStart <= key.PeriodStart {
				b.removeUsage(quota.ID)
				b.usageKeys[quota.ID], b.usages[key] = key, row
			}
		}
		for quota := range e.quotas() {
			if !retained[quota.ID] {
				b.removeUsage(quota.ID)
			}
		}
		*e = next
	}
	// 2. 短暂抑制同一轮附带失败后的再次等待。
	for _, owner := range data.Unavailable {
		b.entry(owner).retryAt = b.now().Add(budgetRetryAfter)
	}
}

// ApplyQuotaUsages 合并当前周期的结算累计，不延长规则有效期。
func (s *Store) ApplyQuotaUsages(rows []billing.QuotaUsage) {
	if s == nil || s.budget == nil {
		return
	}
	b := s.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	// 1. 同周期采用较大的累计值，旧周期不改当前值。
	for _, row := range rows {
		key := billing.QuotaUsageKey{QuotaID: row.QuotaID, PeriodStart: row.PeriodStart}
		if b.usageKeys[row.QuotaID] != key {
			continue
		}
		if current, ok := b.usages[key]; ok && current.Metric == row.Metric && row.Used > current.Used {
			b.usages[key] = row
		}
	}
}

// InvalidateBudget 标记配置已改变，已缓存对象继续提供旧值并后台补查。
func (s *Store) InvalidateBudget(owners []billing.QuotaOwner) {
	if s == nil || s.budget == nil || len(owners) == 0 {
		return
	}
	b := s.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	// 1. 作废在途查询，并批量更新已缓存的对象。
	b.revision++
	clear(b.flights)
	var reload []billing.QuotaOwner
	for _, owner := range owners {
		if node := b.entries[owner]; node != nil {
			e := node.Value.(*budgetEntry)
			if slices.Contains(reload, owner) {
				continue
			}
			e.invalid = true
			e.retryAt = time.Time{}
			reload = append(reload, owner)
		}
	}
	if b.session != nil && len(reload) != 0 {
		s.startBudgetFetchLocked(reload, true)
	}
}
