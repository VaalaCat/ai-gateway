package dao

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type WalletBalance struct {
	Remaining int64
	Used      int64
}

// ListFundingSources 按扣款次序返回用户在指定时刻持有的来源和额度。
func (q *adminBillingQuery) ListFundingSources(userID uint, at time.Time) ([]billing.FundingSource, error) {
	// 1. 读取单个用户的当前资金来源。
	return q.ListFundingSourcesForUsers([]uint{userID}, at)
}

// ListFundingSourcesForUsers 批量返回用户在指定时刻的来源和额度。
func (q *adminBillingQuery) ListFundingSourcesForUsers(userIDs []uint, at time.Time) ([]billing.FundingSource, error) {
	// 1. 查询有效来源，再批量读取其额度。
	var rows []models.FundingSource
	seen := make(map[uint]bool)
	for chunk := range slices.Chunk(userIDs, quotaBatchSize) {
		var batch []models.FundingSource
		if err := q.ctx.GetCoreDB().Where("user_id IN ?", chunk).
			Where("(starts_at = 0 OR starts_at <= ?) AND (expires_at = 0 OR expires_at > ?)", at.Unix(), at.Unix()).
			Order("priority DESC, id ASC").Find(&batch).Error; err != nil {
			return nil, err
		}
		for _, row := range batch {
			if !seen[row.ID] {
				rows = append(rows, row)
				seen[row.ID] = true
			}
		}
	}
	owners := make([]billing.QuotaOwner, 0, len(rows))
	for _, row := range rows {
		owners = append(owners, billing.QuotaOwner{OwnerType: billing.OwnerFundingSource, OwnerID: row.ID})
	}
	quotas, err := q.ListQuotas(owners, at)
	if err != nil {
		return nil, err
	}
	bySource := make(map[uint][]billing.Quota)
	for _, quota := range quotas {
		bySource[quota.OwnerID] = append(bySource[quota.OwnerID], quota)
	}
	// 2. 将额度组装到对应来源。
	out := make([]billing.FundingSource, 0, len(rows))
	for _, row := range rows {
		out = append(out, billing.FundingSource{ID: row.ID, UserID: row.UserID, PlanID: row.PlanID, Name: row.Name, GrantMethod: row.GrantMethod, IsWallet: row.IsWallet, Priority: row.Priority,
			StartsAt: timeOrZero(row.StartsAt), ExpiresAt: timeOrZero(row.ExpiresAt), Quotas: bySource[row.ID]})
	}
	return out, nil
}

// EnsureWallet 初始化用户的永久钱包，已存在时保留原始累计与上限。
func (m *adminBillingMutation) EnsureWallet(userID uint, limit, used int64) (uint, error) {
	// 1. 同一核心写事务内取得用户锁并插入唯一钱包。
	var id uint
	err := RunInCoreTx(m.ctx, func(tx *baseContext) error {
		mutation := &adminBillingMutation{ctx: tx}
		found, err := mutation.LockBillingUser(userID)
		if err != nil {
			return err
		}
		if !found {
			return gorm.ErrRecordNotFound
		}
		db := tx.GetCoreDB()
		source := models.FundingSource{UserID: userID, Name: "钱包", IsWallet: true}
		created := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&source)
		if created.Error != nil {
			return created.Error
		}
		if created.RowsAffected == 0 {
			if err := db.Where("user_id = ? AND is_wallet = 1", userID).First(&source).Error; err != nil {
				return err
			}
			id = source.ID
			return nil
		}
		// 2. 只给新钱包创建永久额度和初始余额。
		quota := billing.Quota{OwnerType: billing.OwnerFundingSource, OwnerID: source.ID, QuotaSpec: billing.QuotaSpec{
			Metric: billing.MetricBilledCost, Limit: limit, Period: billing.Period{Kind: billing.PeriodLifetime},
		}}
		if err := mutation.insertQuota(&quota); err != nil {
			return err
		}
		if used != 0 {
			if err := mutation.ApplyQuotaDeltas([]billing.QuotaUsage{{QuotaID: quota.ID, Metric: quota.Metric, Used: used}}); err != nil {
				return err
			}
		}
		id = source.ID
		return nil
	})
	return id, err
}

// AdjustWallet 调整已存在的钱包上限，不重置已用量。
func (m *adminBillingMutation) AdjustWallet(userID uint, delta int64) error {
	// 1. 对用户永久钱包额度执行一次原子调整。
	db := m.ctx.GetCoreDB()
	wallet := db.Model(&models.FundingSource{}).Select("id").Where("user_id = ? AND is_wallet = 1", userID)
	query := db.Model(&models.Quota{}).Where("owner_type = ? AND owner_id IN (?) AND metric = ? AND period_kind = ? AND expires_at = 0",
		billing.OwnerFundingSource, wallet, billing.MetricBilledCost, billing.PeriodLifetime)
	used := `COALESCE((SELECT used FROM quota_usages WHERE quota_id = quotas.id AND period_start = 0), 0)`
	if delta > 0 {
		query = query.Where(`"limit" <= ? AND "limit" - `+used+` <= ?`, math.MaxInt64-delta, math.MaxInt64-delta)
	}
	if delta < 0 {
		query = query.Where(`"limit" >= ? AND "limit" - `+used+` >= ?`, math.MinInt64-delta, math.MinInt64-delta)
	}
	result := query.UpdateColumn("limit", gorm.Expr("\"limit\" + ?", delta))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrQuotaOutOfRange
	}
	return nil
}

// WalletBalances 批量读取永久钱包余额；未开通用户没有对应条目。
func (q *adminBillingQuery) WalletBalances(userIDs []uint) (map[uint]WalletBalance, error) {
	// 1. 联查上限和永久周期累计值。
	balances := make(map[uint]WalletBalance, len(userIDs))
	for chunk := range slices.Chunk(userIDs, quotaBatchSize) {
		var rows []struct {
			UserID uint
			WalletBalance
		}
		err := q.ctx.GetCoreDB().Table("funding_sources AS f").
			Select("f.user_id, q.\"limit\" - COALESCE(u.used, 0) AS remaining, COALESCE(u.used, 0) AS used").
			Joins("JOIN quotas AS q ON q.owner_id = f.id AND q.owner_type = ? AND q.metric = ? AND q.period_kind = ? AND q.expires_at = 0", billing.OwnerFundingSource, billing.MetricBilledCost, billing.PeriodLifetime).
			Joins("LEFT JOIN quota_usages AS u ON u.quota_id = q.id AND u.period_start = 0").
			Where("f.is_wallet = 1 AND f.user_id IN ?", chunk).Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			balances[row.UserID] = row.WalletBalance
		}
	}
	return balances, nil
}

func (q *adminBillingQuery) GetPlan(id uint) (*models.Plan, error) {
	if id == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	var plan models.Plan
	err := q.ctx.GetCoreDB().First(&plan, id).Error
	return &plan, err
}

func (q *adminBillingQuery) FindFundingOperation(userID uint, operationID string) (*models.FundingSource, error) {
	var source models.FundingSource
	err := q.ctx.GetCoreDB().Where("user_id = ? AND operation_id = ?", userID, operationID).Take(&source).Error
	return &source, err
}

func (q *adminBillingQuery) GetFundingSource(id uint) (*models.FundingSource, error) {
	if id == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	var source models.FundingSource
	err := q.ctx.GetCoreDB().Take(&source, id).Error
	return &source, err
}

func (q *adminBillingQuery) ListFundingRecords(opts ListOptions, ids []uint, userID uint) ([]models.FundingSource, int64, error) {
	db := q.ctx.GetCoreDB().Model(&models.FundingSource{})
	if len(ids) > 0 {
		db = db.Where("id IN ?", ids)
	}
	if userID != 0 {
		db = db.Where("user_id = ? AND is_wallet = 0", userID)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []models.FundingSource
	err := db.Order("id DESC").Offset(opts.Offset()).Limit(opts.PageSize).Find(&rows).Error
	return rows, total, err
}

// FundingSourceOption 是日志筛选可选的一个钱包或套餐实例。
type FundingSourceOption struct {
	ID       uint   `json:"id"`
	Name     string `json:"name"`
	PlanID   uint   `json:"plan_id"`
	IsWallet bool   `json:"is_wallet"`
}

// ListFundingSourceOptions 分页读取指定用户的来源，包括钱包和过期套餐。
func (q *adminBillingQuery) ListFundingSourceOptions(opts ListOptions, userID uint) ([]FundingSourceOption, int64, error) {
	// 1. 先按用户计数，再按实例编号倒序读取当前页的可见字段。
	db := q.ctx.GetCoreDB().Model(&models.FundingSource{}).Where("user_id = ?", userID)
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	rows := []FundingSourceOption{}
	err := db.Select("id", "name", "plan_id", "is_wallet").Order("id DESC").Offset(opts.Offset()).Limit(opts.PageSize).Find(&rows).Error
	return rows, total, err
}

func (q *adminBillingQuery) ListQuotaRecords(opts ListOptions, ids []uint, owner billing.QuotaOwner) ([]models.Quota, int64, error) {
	db := q.ctx.GetCoreDB().Model(&models.Quota{})
	if len(ids) > 0 {
		db = db.Where("id IN ?", ids)
	}
	if owner.OwnerType != "" {
		db = db.Where("owner_type = ?", owner.OwnerType)
	}
	if owner.OwnerID != 0 {
		db = db.Where("owner_id = ?", owner.OwnerID)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []models.Quota
	err := db.Order("id DESC").Offset(opts.Offset()).Limit(opts.PageSize).Find(&rows).Error
	return rows, total, err
}

func (m *adminBillingMutation) SetPlanPurchasable(id uint, enabled bool) error {
	return billingUpdateResult(m.ctx.GetCoreDB().Model(&models.Plan{}).Where("id = ?", id).UpdateColumn("purchasable", enabled))
}

// UpdateFundingSource 修改非钱包来源及随该来源到期的额度。
func (m *adminBillingMutation) UpdateFundingSource(id uint, name *string, priority *int, expiresAt *int64) (*models.FundingSource, error) {
	var source *models.FundingSource
	err := RunInCoreTx(m.ctx, func(tx *baseContext) error {
		// 1. 取得写权限后读取旧到期时间。
		mutation := &adminBillingMutation{ctx: tx}
		if _, err := mutation.LockBillingUser(0); err != nil {
			return err
		}
		var err error
		source, err = (&adminBillingQuery{ctx: tx}).GetFundingSource(id)
		if err != nil {
			return err
		}
		if source.IsWallet {
			return ErrQuotaOutOfRange
		}
		changes := map[string]any{}
		if name != nil {
			source.Name = *name
			changes["name"] = *name
		}
		if priority != nil {
			source.Priority = *priority
			changes["priority"] = *priority
		}
		db := tx.GetCoreDB()
		// 2. 只更新共享原到期时间的规则，保留单独停用或替换的历史规则。
		if expiresAt != nil && *expiresAt != source.ExpiresAt {
			if *expiresAt < 0 || (*expiresAt != 0 && *expiresAt < source.StartsAt) {
				return ErrQuotaOutOfRange
			}
			if err := db.Model(&models.Quota{}).Where("owner_type = ? AND owner_id = ? AND expires_at = ? AND ended = 0", billing.OwnerFundingSource, id, source.ExpiresAt).UpdateColumn("expires_at", *expiresAt).Error; err != nil {
				return err
			}
			source.ExpiresAt = *expiresAt
			changes["expires_at"] = *expiresAt
		}
		if len(changes) == 0 {
			return nil
		}
		return billingUpdateResult(db.Model(source).Updates(changes))
	})
	return source, err
}

func (m *adminBillingMutation) EndFundingSource(id uint, at time.Time) error {
	return RunInCoreTx(m.ctx, func(tx *baseContext) error {
		mutation := &adminBillingMutation{ctx: tx}
		if _, err := mutation.LockBillingUser(0); err != nil {
			return err
		}
		source, err := (&adminBillingQuery{ctx: tx}).GetFundingSource(id)
		if err != nil {
			return err
		}
		if source.IsWallet || (source.ExpiresAt != 0 && source.ExpiresAt <= at.Unix()) {
			return gorm.ErrRecordNotFound
		}
		expiresAt := max(source.StartsAt, at.Unix())
		_, err = mutation.UpdateFundingSource(id, nil, nil, &expiresAt)
		return err
	})
}

func billingUpdateResult(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func (q *adminBillingQuery) ListPlans(opts ListOptions) ([]models.Plan, int64, error) {
	return q.ListPlanRecords(opts, nil, false)
}

func (q *adminBillingQuery) ListPlanRecords(opts ListOptions, ids []uint, purchasableOnly bool) ([]models.Plan, int64, error) {
	db := q.ctx.GetCoreDB().Model(&models.Plan{})
	if len(ids) > 0 {
		db = db.Where("id IN ?", ids)
	}
	if purchasableOnly {
		db = db.Where("purchasable = ?", true)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var plans []models.Plan
	err := db.Order("id ASC").Offset(opts.Offset()).Limit(opts.PageSize).Find(&plans).Error
	return plans, total, err
}

func (m *adminBillingMutation) CreatePlan(plan *models.Plan) error {
	if err := validatePlan(plan); err != nil {
		return err
	}
	return m.ctx.GetCoreDB().Create(plan).Error
}

func (m *adminBillingMutation) UpdatePlan(plan *models.Plan) error {
	if err := validatePlan(plan); err != nil {
		return err
	}
	result := m.ctx.GetCoreDB().Model(&models.Plan{}).Where("id = ?", plan.ID).
		Select("Name", "Description", "Price", "DurationDays", "Priority", "Quotas", "Purchasable").Updates(plan)
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

func (m *adminBillingMutation) DeletePlan(id uint) error {
	return m.ctx.GetCoreDB().Delete(&models.Plan{}, id).Error
}

// CreateFundingSource 写入套餐实例，并将模板规则复制为独立的额度。
func (m *adminBillingMutation) CreateFundingSource(source *models.FundingSource, quotas []billing.QuotaSpec) error {
	// 1. 校验规则并在同一核心事务内写入来源与额度。
	if source.IsWallet || len(quotas) == 0 {
		return fmt.Errorf("invalid subscription source")
	}
	return RunInCoreTx(m.ctx, func(tx *baseContext) error {
		if err := tx.GetCoreDB().Create(source).Error; err != nil {
			return err
		}
		mutation := &adminBillingMutation{ctx: tx}
		for _, spec := range quotas {
			starts := timeOrZero(source.StartsAt)
			if spec.Period.Kind == billing.PeriodInterval && spec.Period.Anchor.IsZero() {
				spec.Period.Anchor = starts
			}
			if err := mutation.CreateQuota(&billing.Quota{OwnerType: billing.OwnerFundingSource, OwnerID: source.ID, StartsAt: starts,
				ExpiresAt: timeOrZero(source.ExpiresAt), QuotaSpec: spec}); err != nil {
				return err
			}
		}
		return nil
	})
}

func validatePlan(plan *models.Plan) error {
	if plan.Price < 0 || plan.DurationDays <= 0 || plan.DurationDays > 36500 || len(plan.Quotas) == 0 {
		return fmt.Errorf("invalid plan price, duration or quotas")
	}
	for _, quota := range plan.Quotas {
		if err := quota.Validate(); err != nil {
			return err
		}
	}
	return nil
}
