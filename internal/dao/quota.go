package dao

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const quotaBatchSize = 200

type QuotaUsageRecord struct {
	QuotaID     uint              `json:"quota_id"`
	OwnerType   billing.OwnerType `json:"owner_type"`
	OwnerID     uint              `json:"owner_id"`
	PeriodStart int64             `json:"period_start"`
	Metric      billing.Metric    `json:"metric"`
	Used        int64             `json:"used"`
}

func (q *adminBillingQuery) GetQuotaRecord(id uint) (*models.Quota, error) {
	if id == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	var quota models.Quota
	err := q.ctx.GetCoreDB().Take(&quota, id).Error
	return &quota, err
}

// ListQuotaUsageRecords 按额度归属和周期分页读取累计记录。
func (q *adminBillingQuery) ListQuotaUsageRecords(opts ListOptions, owner billing.QuotaOwner, quotaID uint, period *int64, metric billing.Metric) ([]QuotaUsageRecord, int64, error) {
	// 1. 联查额度归属，再读取指定页。
	db := q.ctx.GetCoreDB().Table("quota_usages AS u").Joins("JOIN quotas AS q ON q.id = u.quota_id")
	if owner.OwnerType != "" {
		db = db.Where("q.owner_type = ?", owner.OwnerType)
	}
	if owner.OwnerID != 0 {
		db = db.Where("q.owner_id = ?", owner.OwnerID)
	}
	if quotaID != 0 {
		db = db.Where("u.quota_id = ?", quotaID)
	}
	if period != nil {
		db = db.Where("u.period_start = ?", *period)
	}
	if metric != "" {
		db = db.Where("u.metric = ?", metric)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []QuotaUsageRecord
	err := db.Select("u.*, q.owner_type, q.owner_id").Order("u.period_start DESC, u.quota_id ASC").Offset(opts.Offset()).Limit(opts.PageSize).Scan(&rows).Error
	return rows, total, err
}

// SetQuotaUsage 用管理员指定的值替换当前周期用量。
func (m *adminBillingMutation) SetQuotaUsage(id uint, at time.Time, periodStart, used int64) error {
	// 1. 按已保存规则校验当前周期，并写入该规则的计量方式。
	row, err := (&adminBillingQuery{ctx: m.ctx}).GetQuotaRecord(id)
	if err != nil {
		return err
	}
	quota, err := billingQuota(*row)
	if err != nil {
		return err
	}
	if used < 0 || quota.Period.StartAt(at) != periodStart || row.StartsAt > at.Unix() || (row.ExpiresAt != 0 && row.ExpiresAt <= at.Unix()) {
		return ErrQuotaOutOfRange
	}
	return m.ctx.GetCoreDB().Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "quota_id"}, {Name: "period_start"}}, DoUpdates: clause.AssignmentColumns([]string{"used"})}).
		Create(&models.QuotaUsage{QuotaID: id, PeriodStart: periodStart, Metric: quota.Metric, Used: used}).Error
}

// ListQuotas 批量读取各归属在指定时刻生效的额度。
func (q *adminBillingQuery) ListQuotas(owners []billing.QuotaOwner, at time.Time) ([]billing.Quota, error) {
	// 1. 按完整归属对查询，每批限制 SQLite 参数数。
	var out []billing.Quota
	seen := make(map[billing.QuotaOwner]bool)
	owners = slices.DeleteFunc(slices.Clone(owners), func(owner billing.QuotaOwner) bool {
		duplicate := seen[owner]
		seen[owner] = true
		return duplicate
	})
	for chunk := range slices.Chunk(owners, quotaBatchSize) {
		pairs := make([][]any, 0, len(chunk))
		for _, owner := range chunk {
			pairs = append(pairs, []any{owner.OwnerType, owner.OwnerID})
		}
		var rows []models.Quota
		if err := q.ctx.GetCoreDB().Where("(owner_type, owner_id) IN ?", pairs).
			Where("(starts_at = 0 OR starts_at <= ?) AND (expires_at = 0 OR expires_at > ?)", at.Unix(), at.Unix()).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			quota, err := billingQuota(row)
			if err != nil {
				return nil, err
			}
			out = append(out, quota)
		}
	}
	slices.SortFunc(out, func(a, b billing.Quota) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

// LoadQuotaUsages 批量读取匹配完整周期键的累计记录。
func (q *adminBillingQuery) LoadQuotaUsages(keys []billing.QuotaUsageKey) ([]billing.QuotaUsage, error) {
	// 1. 按完整键查询；没有记录的键不返回。
	var out []billing.QuotaUsage
	seen := make(map[billing.QuotaUsageKey]bool)
	keys = slices.DeleteFunc(slices.Clone(keys), func(key billing.QuotaUsageKey) bool {
		duplicate := seen[key]
		seen[key] = true
		return duplicate
	})
	for chunk := range slices.Chunk(keys, quotaBatchSize) {
		pairs := make([][]any, 0, len(chunk))
		for _, key := range chunk {
			pairs = append(pairs, []any{key.QuotaID, key.PeriodStart})
		}
		var rows []billing.QuotaUsage
		if err := q.ctx.GetCoreDB().Table("quota_usages").Where("(quota_id, period_start) IN ?", pairs).Find(&rows).Error; err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	slices.SortFunc(out, compareQuotaUsage)
	return out, nil
}

// ApplyQuotaDeltas 原子累加指定周期的用量，保留首次写入的计量方式。
func (m *adminBillingMutation) ApplyQuotaDeltas(deltas []billing.QuotaUsage) error {
	// 1. 在当前核心事务中按额度 ID 和周期顺序累计。
	if len(deltas) == 0 {
		return nil
	}
	ordered := slices.Clone(deltas)
	slices.SortStableFunc(ordered, compareQuotaUsage)
	rows := make([]models.QuotaUsage, 0, len(ordered))
	for _, delta := range ordered {
		rows = append(rows, models.QuotaUsage(delta))
	}
	return m.ctx.GetCoreDB().Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "quota_id"}, {Name: "period_start"}},
		DoUpdates: clause.Assignments(map[string]any{"used": gorm.Expr("quota_usages.used + excluded.used")}),
	}).CreateInBatches(&rows, quotaBatchSize).Error
}

// LockBillingUser 取得核心库写权限并判断非系统用户是否存在。
func (m *adminBillingMutation) LockBillingUser(userID uint) (bool, error) {
	// 1. 在当前事务发出不改字段的写语句；系统请求只取得写权限。
	result := m.ctx.GetCoreDB().Exec("UPDATE users SET id = id WHERE id = ?", userID)
	return result.Error == nil && userID != 0 && result.RowsAffected != 0, result.Error
}

// CreateQuota 新建一条已校验的额度规则。
func (m *adminBillingMutation) CreateQuota(quota *billing.Quota) error {
	// 1. 校验并写入配置。
	if err := quota.QuotaSpec.Validate(); err != nil {
		return err
	}
	return m.insertQuota(quota)
}

func (m *adminBillingMutation) insertQuota(quota *billing.Quota) error {
	row := models.Quota{
		OwnerType: quota.OwnerType, OwnerID: quota.OwnerID, Metric: quota.Metric, Limit: quota.Limit,
		PeriodKind: quota.Period.Kind, PeriodAnchor: unixOrZero(quota.Period.Anchor), PeriodTimezone: quota.Period.Anchor.Location().String(),
		PeriodDurationSeconds: int64(quota.Period.Duration / time.Second), StartsAt: unixOrZero(quota.StartsAt), ExpiresAt: unixOrZero(quota.ExpiresAt),
	}
	if err := m.ctx.GetCoreDB().Create(&row).Error; err != nil {
		return err
	}
	quota.ID = row.ID
	return nil
}

// UpdateQuota 修改额度上限，或在计量方式及周期变更时创建新额度。
func (m *adminBillingMutation) UpdateQuota(id uint, spec billing.QuotaSpec, at time.Time) (uint, error) {
	// 1. 校验规则，并在一个核心事务中保留历史或更新上限。
	if err := spec.Validate(); err != nil {
		return 0, err
	}
	var nextID uint
	err := RunInCoreTx(m.ctx, func(tx *baseContext) error {
		var row models.Quota
		db := tx.GetCoreDB()
		if err := db.First(&row, id).Error; err != nil {
			return err
		}
		quota, err := billingQuota(row)
		if err != nil {
			return err
		}
		if quota.Metric == spec.Metric && quota.Period.Kind == spec.Period.Kind &&
			quota.Period.Duration == spec.Period.Duration && unixOrZero(quota.Period.Anchor) == unixOrZero(spec.Period.Anchor) &&
			quota.Period.Anchor.Location().String() == spec.Period.Anchor.Location().String() {
			nextID = id
			return db.Model(&row).UpdateColumn("limit", spec.Limit).Error
		}
		mutation := &adminBillingMutation{ctx: tx}
		if err := mutation.EndQuota(id, at); err != nil {
			return err
		}
		quota.StartsAt, quota.QuotaSpec = at, spec
		if err := mutation.CreateQuota(&quota); err != nil {
			return err
		}
		nextID = quota.ID
		return nil
	})
	return nextID, err
}

// EndQuota 停止额度规则，保留该记录供早于停止时刻的请求查询。
func (m *adminBillingMutation) EndQuota(id uint, at time.Time) error {
	// 1. 仅结束当前仍生效或未来到期的规则。
	result := m.ctx.GetCoreDB().Model(&models.Quota{}).Where("id = ? AND (expires_at = 0 OR expires_at > ?)", id, at.Unix()).UpdateColumns(map[string]any{"expires_at": at.Unix(), "ended": true})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func compareQuotaUsage(a, b billing.QuotaUsage) int {
	if order := cmp.Compare(a.QuotaID, b.QuotaID); order != 0 {
		return order
	}
	return cmp.Compare(a.PeriodStart, b.PeriodStart)
}

func billingQuota(row models.Quota) (billing.Quota, error) {
	loc, err := time.LoadLocation(row.PeriodTimezone)
	if err != nil {
		return billing.Quota{}, fmt.Errorf("quota %d timezone: %w", row.ID, err)
	}
	anchor := time.Time{}
	if row.PeriodAnchor != 0 || (row.PeriodTimezone != "" && row.PeriodTimezone != "UTC") {
		anchor = time.Unix(row.PeriodAnchor, 0).In(loc)
	}
	return billing.Quota{
		ID: row.ID, OwnerType: row.OwnerType, OwnerID: row.OwnerID, StartsAt: timeOrZero(row.StartsAt), ExpiresAt: timeOrZero(row.ExpiresAt),
		QuotaSpec: billing.QuotaSpec{Metric: row.Metric, Limit: row.Limit, Period: billing.Period{
			Kind: row.PeriodKind, Anchor: anchor, Duration: time.Duration(row.PeriodDurationSeconds) * time.Second,
		}},
	}, nil
}

func unixOrZero(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.Unix()
}

func timeOrZero(seconds int64) time.Time {
	if seconds == 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}
