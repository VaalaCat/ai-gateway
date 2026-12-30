package billing

import (
	"encoding/json"
	"fmt"
	"time"
)

type periodJSON struct {
	Kind            PeriodKind `json:"kind"`
	Anchor          time.Time  `json:"anchor"`
	Timezone        string     `json:"timezone"`
	DurationSeconds int64      `json:"duration_seconds"`
}

// MarshalJSON 写出周期种类、当地锚点、时区名称及整秒时长。
func (p Period) MarshalJSON() ([]byte, error) {
	// 1. 从锚点单独取出时区名称。
	return json.Marshal(periodJSON{Kind: p.Kind, Anchor: p.Anchor, Timezone: p.Anchor.Location().String(), DurationSeconds: int64(p.Duration / time.Second)})
}

// UnmarshalJSON 从名称恢复锚点所用的日历时区。
func (p *Period) UnmarshalJSON(raw []byte) error {
	// 1. 解码并恢复锚点时区。
	var fields periodJSON
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	loc, err := time.LoadLocation(fields.Timezone)
	if err != nil {
		return err
	}
	if !fields.Anchor.IsZero() {
		fields.Anchor = fields.Anchor.In(loc)
	}
	if fields.DurationSeconds > int64((1<<63-1)/time.Second) || fields.DurationSeconds < -int64((1<<63-1)/time.Second) {
		return fmt.Errorf("period duration out of range: %d", fields.DurationSeconds)
	}
	*p = Period{Kind: fields.Kind, Anchor: fields.Anchor, Duration: time.Duration(fields.DurationSeconds) * time.Second}
	return nil
}

// StartAt 返回 at 所在周期的起点，永久周期返回 0。
func (p Period) StartAt(at time.Time) int64 {
	// 1. 计算包含 at 的周期。
	start, _ := p.bounds(at)
	return start
}

// NextAt 返回 at 所在周期的下一起点，永久周期返回 0。
func (p Period) NextAt(at time.Time) int64 {
	// 1. 计算包含 at 的周期及其下一边界。
	_, next := p.bounds(at)
	return next
}

// bounds 计算固定或日历周期的前后边界。
func (p Period) bounds(at time.Time) (start, next int64) {
	// 1. 固定周期从锚点以整秒向下取整。
	anchor := p.Anchor
	if p.Kind == PeriodInterval {
		seconds := int64(p.Duration / time.Second)
		if seconds <= 0 {
			return 0, 0
		}
		origin := int64(0)
		if !anchor.IsZero() {
			origin = anchor.Unix()
		}
		offset := (at.Unix() - origin) % seconds
		if offset < 0 {
			offset += seconds
		}
		start = at.Unix() - offset
		return start, start + seconds
	}
	// 2. 日历周期从当地日期和原始锚点时刻计算。
	if anchor.IsZero() {
		anchor = time.Date(1970, 1, 5, 0, 0, 0, 0, time.UTC)
		if p.Kind == PeriodMonthly {
			anchor = anchor.AddDate(0, 0, -4)
		}
	}
	loc := anchor.Location()
	at = at.In(loc)
	year, month, day := at.Date()
	hour, minute, second := anchor.Clock()
	date := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, hour, minute, second, 0, loc) }
	switch p.Kind {
	case PeriodDaily, PeriodWeekly:
		step := 1
		if p.Kind == PeriodWeekly {
			step = 7
			day -= (int(at.Weekday()) - int(anchor.Weekday()) + 7) % 7
		}
		if date(year, month, day).After(at) {
			day -= step
		}
		return date(year, month, day).Unix(), date(year, month, day+step).Unix()
	case PeriodMonthly:
		monthStart := func(m time.Month) time.Time {
			lastDay := time.Date(year, m+1, 0, 12, 0, 0, 0, loc).Day()
			return date(year, m, min(anchor.Day(), lastDay))
		}
		if monthStart(month).After(at) {
			month--
		}
		return monthStart(month).Unix(), monthStart(month + 1).Unix()
	default:
		return 0, 0
	}
}

// Validate 校验一条常规额度的单位、上限与周期。
func (q QuotaSpec) Validate() error {
	// 1. 校验计量方式和非负上限。
	switch q.Metric {
	case MetricRawCost, MetricBilledCost, MetricTokens, MetricCalls:
	default:
		return fmt.Errorf("unknown quota metric %q", q.Metric)
	}
	if q.Limit < 0 {
		return fmt.Errorf("quota limit must not be negative: %d", q.Limit)
	}
	// 2. 校验周期种类和固定周期的整秒时长。
	switch q.Period.Kind {
	case PeriodLifetime, PeriodDaily, PeriodWeekly, PeriodMonthly:
	case PeriodInterval:
		if q.Period.Duration <= 0 || q.Period.Duration%time.Second != 0 {
			return fmt.Errorf("interval duration must be positive whole seconds")
		}
	default:
		return fmt.Errorf("unknown quota period %q", q.Period.Kind)
	}
	return nil
}
