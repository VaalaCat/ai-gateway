package dao

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"gorm.io/gorm"
)

const billingCleanupProtection = 72 * time.Hour

// billingCleanupSnapshot 保存本轮尚未扫描的最大 rowid 和预览时确定的截止秒。
type billingCleanupSnapshot struct {
	MaxRowID int64
	Cutoff   int64
}

func (s billingCleanupSnapshot) encode() string {
	return fmt.Sprintf("%d:%d", s.MaxRowID, s.Cutoff)
}

func parseBillingCleanupSnapshot(value string) (billingCleanupSnapshot, error) {
	rowID, cutoff, _ := strings.Cut(value, ":")
	maxRowID, idErr := strconv.ParseInt(rowID, 10, 64)
	seconds, cutoffErr := strconv.ParseInt(cutoff, 10, 64)
	if idErr != nil || cutoffErr != nil || maxRowID <= 0 {
		return billingCleanupSnapshot{}, ErrInvalidCleanupSnapshot
	}
	return billingCleanupSnapshot{MaxRowID: maxRowID, Cutoff: seconds}, nil
}

// previewBillingCleanup 在同一读事务内统计所有记录与可清理记录。
func previewBillingCleanup(db *gorm.DB, spec CleanupTableSpec, cutoff, now time.Time) (CleanupTablePreview, error) {
	preview := CleanupTablePreview{Database: spec.Database, Table: spec.Name}
	snapshot := billingCleanupSnapshot{Cutoff: min(cutoff.Unix(), now.Add(-billingCleanupProtection).Unix())}
	err := db.Transaction(func(tx *gorm.DB) error {
		// 1. 读取物理表总数与本轮 rowid 上限。
		var totals struct{ Total, MaxRowID int64 }
		if err := tx.Table(spec.Name).Select("COUNT(*) AS total, COALESCE(MAX(rowid), 0) AS max_row_id").Scan(&totals).Error; err != nil {
			return err
		}
		preview.Total, snapshot.MaxRowID = totals.Total, totals.MaxRowID
		if snapshot.MaxRowID == 0 {
			return nil
		}
		// 2. 只统计截止日期和保护期允许删除的行。
		if spec.Policy == cleanupTablePolicyAPIBilling {
			return apiBillingCleanupScope(tx, snapshot).Count(&preview.ToDelete).Error
		}
		return scanQuotaUsageCleanup(tx, snapshot, 0, func(_ int64, eligible bool) {
			if eligible {
				preview.ToDelete++
			}
		})
	})
	if err != nil {
		return CleanupTablePreview{}, err
	}
	if preview.ToDelete > 0 {
		preview.SnapshotMaxKey = snapshot.encode()
	}
	return preview, nil
}

// deleteBillingCleanupBatch 倒序检查并删除一批计费记录，返回尚未扫描的上限。
func deleteBillingCleanupBatch(db *gorm.DB, spec CleanupTableSpec, req CleanupTableRequest, now time.Time, limit int) (CleanupBatchResult, error) {
	// 1. 每批重新应用后端保护期，且不得放宽预览时的截止时间。
	snapshot, err := parseBillingCleanupSnapshot(req.SnapshotMaxKey)
	if err != nil {
		return CleanupBatchResult{}, err
	}
	snapshot.Cutoff = min(snapshot.Cutoff, req.Cutoff.Unix(), now.Add(-billingCleanupProtection).Unix())
	var result CleanupBatchResult
	err = db.Transaction(func(tx *gorm.DB) error {
		// 2. 多读一行作为续批上限，只收集本批已校验的 rowid。
		ids := make([]int64, 0, limit)
		scanned := 0
		visit := func(id int64, eligible bool) {
			scanned++
			if scanned > limit {
				result.HasMore = true
				snapshot.MaxRowID = id
				result.NextSnapshotMaxKey = snapshot.encode()
			} else if eligible {
				ids = append(ids, id)
			}
		}
		if spec.Policy == cleanupTablePolicyAPIBilling {
			var candidates []int64
			if err := apiBillingCleanupScope(tx, snapshot).Order("rowid DESC").Limit(limit+1).Pluck("rowid", &candidates).Error; err != nil {
				return err
			}
			for _, id := range candidates {
				visit(id, true)
			}
		} else if err := scanQuotaUsageCleanup(tx, snapshot, limit+1, visit); err != nil {
			return err
		}
		// 3. 在同一写事务内删除刚校验过的物理行。
		if len(ids) == 0 {
			return nil
		}
		deleted := tx.Table(spec.Name).Where("rowid IN ?", ids).Delete(nil)
		result.Deleted = deleted.RowsAffected
		return deleted.Error
	})
	if err != nil {
		return CleanupBatchResult{}, err
	}
	return result, nil
}

func apiBillingCleanupScope(db *gorm.DB, snapshot billingCleanupSnapshot) *gorm.DB {
	return db.Table("api_billing_logs").Where("rowid > 0 AND rowid <= ? AND created_at < ?", snapshot.MaxRowID, snapshot.Cutoff)
}

// scanQuotaUsageCleanup 联查同库规则，按 rowid 倒序逐行读取周期。
func scanQuotaUsageCleanup(db *gorm.DB, snapshot billingCleanupSnapshot, limit int, visit func(rowID int64, eligible bool)) error {
	// 1. 先排除不可能已结束的周期、永久额度和缺规则的用量。
	query := db.Table("quota_usages AS u").Joins("JOIN quotas AS q ON q.id = u.quota_id").
		Select("u.rowid, u.period_start, q.id, q.period_kind, COALESCE(q.period_anchor, 0), COALESCE(q.period_timezone, ''), COALESCE(q.period_duration_seconds, 0)").
		Where("u.rowid > 0 AND u.rowid <= ? AND u.period_start < ? AND q.period_kind <> ?", snapshot.MaxRowID, snapshot.Cutoff, billing.PeriodLifetime).
		Where("typeof(u.period_start) = 'integer' AND typeof(q.period_kind) = 'text' AND typeof(COALESCE(q.period_timezone, '')) = 'text'").
		Where("typeof(COALESCE(q.period_anchor, 0)) = 'integer' AND typeof(COALESCE(q.period_duration_seconds, 0)) = 'integer'").
		Order("u.rowid DESC")
	if limit > 0 {
		query = query.Limit(limit)
	}
	rows, err := query.Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	// 2. 用原计费周期计算完整周期的终点，并跳过无效规则和非周期起点。
	var lastQuotaID uint
	var period billing.Period
	var validPeriod bool
	for rows.Next() {
		var rowID, periodStart int64
		var rule models.Quota
		if err := rows.Scan(&rowID, &periodStart, &rule.ID, &rule.PeriodKind, &rule.PeriodAnchor, &rule.PeriodTimezone, &rule.PeriodDurationSeconds); err != nil {
			return err
		}
		if rule.ID != lastQuotaID {
			lastQuotaID = rule.ID
			quota, err := billingQuota(rule)
			period = quota.Period
			validPeriod = err == nil && (period.Kind != billing.PeriodInterval ||
				rule.PeriodDurationSeconds > 0 && rule.PeriodDurationSeconds <= math.MaxInt64/int64(time.Second))
		}
		eligible := false
		if validPeriod {
			at := time.Unix(periodStart, 0)
			end := period.NextAt(at)
			eligible = end > periodStart && end <= snapshot.Cutoff && period.StartAt(at) == periodStart
		}
		visit(rowID, eligible)
	}
	return rows.Err()
}
