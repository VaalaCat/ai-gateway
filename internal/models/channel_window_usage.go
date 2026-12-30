package models

import "gorm.io/gorm"

// ChannelWindowFilter 保存旧日汇总查询的窗口。
type ChannelWindowFilter struct {
	Kind, SinceDate, MonthPrefix string
}

// ChannelWindowTotals 是旧公共渠道日汇总的三个计量值。
type ChannelWindowTotals struct{ Calls, BilledCost, RawCost int64 }

// ReadChannelWindowUsage 汇总指定窗口内已有的公共渠道日统计。
func ReadChannelWindowUsage(logDB *gorm.DB, channelID uint, wf ChannelWindowFilter) (ChannelWindowTotals, error) {
	// 1. 只读公共渠道，按日汇总原口径累计。
	db := logDB.Model(&ChannelDailyBilling{}).Where("channel_id = ? AND private_channel_id = 0", channelID)
	switch wf.Kind {
	case "since":
		db = db.Where("date >= ?", wf.SinceDate)
	case "month":
		db = db.Where("date LIKE ?", wf.MonthPrefix+"%")
	}
	var row ChannelWindowTotals
	err := db.Select("COALESCE(SUM(request_count),0) AS calls, COALESCE(SUM(total_cost),0) AS billed_cost, COALESCE(SUM(raw_cost),0) AS raw_cost").Scan(&row).Error
	return row, err
}
