package protocol

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAPIUsageEntryErrorMessageJSONRoundTripPreservesIndependentAPIFacts(t *testing.T) {
	var want APIUsageEntry
	require.NoError(t, json.Unmarshal([]byte(`{
		"request_id":"request","api_service_id":7,"api_route_id":9,"api_upstream_id":11,
		"source_agent_id":"source","execution_agent_id":"execution","provider_dispatch_known":true,
		"error_message":"connection refused","rate_limit_hit_total":2,"rate_limit_hits_truncated":true,
		"rate_limit_hits":[{"limiter_id":1,"name":"one","dimension":"rate/shared","bucket":"global:0:shared","decision":"allow"}]
	}`), &want))
	encoded, err := json.Marshal(want)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(encoded, &fields))
	require.EqualValues(t, 2, fields["rate_limit_hit_total"])
	require.Equal(t, true, fields["rate_limit_hits_truncated"])
	require.Equal(t, "connection refused", fields["error_message"])
	var got APIUsageEntry
	require.NoError(t, json.Unmarshal(encoded, &got))
	require.Equal(t, want, got)
}

func TestBillingUsageUsesExplicitDispatchOrLegacyModelCounts(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		json                  string
		dispatched, skipCalls bool
		startedAt             int64
	}{
		{"legacy model counts", `{"cache_read_tokens":7,"timestamp":20}`, true, true, 20},
		{"legacy success without counts", `{"status":1,"timestamp":20}`, false, false, 20},
		{"new unsent ignores counts", `{"provider_dispatch_known":true,"prompt_tokens":7,"started_at":10,"timestamp":20}`, false, false, 10},
		{"new sent counts calls", `{"provider_dispatch_known":true,"provider_dispatched":true,"started_at":10}`, true, false, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var entry UsageLogEntry
			require.NoError(t, json.Unmarshal([]byte(tc.json), &entry))
			usage := entry.BillingUsage()
			require.Equal(t, tc.dispatched, usage.Dispatched)
			require.Equal(t, tc.skipCalls, usage.SkipCallCount)
			require.Equal(t, tc.startedAt, entry.BillingStartedAt())
		})
	}
	api := APIUsageEntry{ProviderDispatched: true, Timestamp: 20}
	require.False(t, api.BillingUsage().Dispatched)
	api.ProviderDispatchKnown = true
	require.True(t, api.BillingUsage().Dispatched)
	require.EqualValues(t, 20, api.BillingStartedAt())
}

func TestReportedUsageRequiresExactlyOneTypedEntryAndUsesTypedQueueIdentity(t *testing.T) {
	llm := UsageLogEntry{RequestID: "shared"}
	api := APIUsageEntry{RequestID: "shared"}
	require.False(t, (ReportedUsage{}).Valid())
	require.False(t, (ReportedUsage{LLM: &llm, API: &api}).Valid())
	require.True(t, (ReportedUsage{LLM: &llm}).Valid())
	require.True(t, (ReportedUsage{API: &api}).Valid())
	require.Equal(t, "llm:shared", (ReportedUsage{LLM: &llm}).QueueID())
	require.Equal(t, "api:shared", (ReportedUsage{API: &api}).QueueID())
}

func TestUsageReportDecodesLegacyLogsOnlyAndRoundTripsMixedPayload(t *testing.T) {
	var legacy UsageReport
	require.NoError(t, json.Unmarshal([]byte(`{"agent_id":"legacy","logs":[{"request_id":"llm"}]}`), &legacy))
	require.Equal(t, "llm", legacy.Logs[0].RequestID)
	require.Empty(t, legacy.APIRequests)

	want := UsageReport{
		AgentID: "mixed", Logs: []UsageLogEntry{{RequestID: "llm"}},
		APIRequests: []APIUsageEntry{{RequestID: "api"}},
	}
	raw, err := json.Marshal(want)
	require.NoError(t, err)
	var got UsageReport
	require.NoError(t, json.Unmarshal(raw, &got))
	require.Equal(t, want, got)
}
