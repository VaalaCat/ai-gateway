package billing

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPeriodStartAndNext(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	d := func(y int, m time.Month, day, hour int) time.Time { return time.Date(y, m, day, hour, 0, 0, 0, loc) }
	june15, july15 := d(2024, 6, 15, 10), d(2024, 7, 15, 10)
	p := Period{Kind: PeriodMonthly, Anchor: june15}
	require.Equal(t, june15.Unix(), p.StartAt(july15.Add(-time.Second)))
	require.Equal(t, july15.Unix(), p.NextAt(june15))
	for _, tc := range []struct {
		name            string
		period          Period
		at, start, next time.Time
	}{
		{"interval", Period{Kind: PeriodInterval, Anchor: june15, Duration: 5 * time.Hour}, d(2024, 6, 15, 16), d(2024, 6, 15, 15), d(2024, 6, 15, 20)},
		{"interval before anchor", Period{Kind: PeriodInterval, Anchor: june15, Duration: 5 * time.Hour}, june15.Add(-time.Second), d(2024, 6, 15, 5), june15},
		{"daily", Period{Kind: PeriodDaily, Anchor: june15}, d(2024, 6, 16, 9), june15, d(2024, 6, 16, 10)},
		{"weekly", Period{Kind: PeriodWeekly, Anchor: june15}, d(2024, 6, 22, 9), june15, d(2024, 6, 22, 10)},
		{"short month", Period{Kind: PeriodMonthly, Anchor: d(2023, 1, 31, 10)}, d(2023, 2, 28, 10), d(2023, 2, 28, 10), d(2023, 3, 31, 10)},
		{"leap month", Period{Kind: PeriodMonthly, Anchor: d(2024, 1, 31, 10)}, d(2024, 3, 31, 9), d(2024, 2, 29, 10), d(2024, 3, 31, 10)},
		{"default week", Period{Kind: PeriodWeekly}, june15, time.Date(2024, 6, 10, 0, 0, 0, 0, time.UTC), time.Date(2024, 6, 17, 0, 0, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.start.Unix(), tc.period.StartAt(tc.at))
			require.Equal(t, tc.next.Unix(), tc.period.NextAt(tc.at))
		})
	}
	require.Zero(t, (Period{Kind: PeriodLifetime}).StartAt(june15))
	require.Zero(t, (Period{Kind: PeriodLifetime}).NextAt(june15))
}

func TestPeriodRoundTrip(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	p := Period{Kind: PeriodDaily, Anchor: time.Date(2024, 3, 9, 10, 0, 0, 0, loc)}
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	require.JSONEq(t, `{"kind":"daily","anchor":"2024-03-09T10:00:00-05:00","timezone":"America/New_York","duration_seconds":0}`, string(raw))
	var decoded Period
	require.NoError(t, json.Unmarshal(raw, &decoded))
	next := time.Date(2024, 3, 10, 10, 0, 0, 0, loc)
	require.Equal(t, next.Unix(), decoded.NextAt(p.Anchor))
	require.Equal(t, next.Unix(), decoded.StartAt(next))
	require.Equal(t, loc.String(), decoded.Anchor.Location().String())
}

func TestQuotaSpecValidation(t *testing.T) {
	for _, tc := range []struct {
		quota QuotaSpec
		valid bool
	}{
		{QuotaSpec{Metric: MetricCalls, Period: Period{Kind: PeriodLifetime}}, true},
		{QuotaSpec{Metric: MetricCalls, Limit: -1, Period: Period{Kind: PeriodLifetime}}, false},
		{QuotaSpec{Metric: "money", Period: Period{Kind: PeriodLifetime}}, false},
		{QuotaSpec{Metric: MetricCalls, Period: Period{Kind: "somewhere"}}, false},
		{QuotaSpec{Metric: MetricCalls, Period: Period{Kind: PeriodInterval}}, false},
		{QuotaSpec{Metric: MetricCalls, Period: Period{Kind: PeriodInterval, Duration: 5 * time.Hour}}, true},
	} {
		require.Equal(t, tc.valid, tc.quota.Validate() == nil)
	}
}
