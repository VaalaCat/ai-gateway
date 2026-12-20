package reporter

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/pkg/apiattempt"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type recordingGenericAPIUsageMetrics struct {
	dropped atomic.Uint64
	slimmed atomic.Uint64
}

func (m *recordingGenericAPIUsageMetrics) AddUsageDropped(count uint64) { m.dropped.Add(count) }
func (m *recordingGenericAPIUsageMetrics) AddTraceSlimmed(count uint64) { m.slimmed.Add(count) }

func apiUsage(id string) protocol.ReportedUsage {
	return protocol.ReportedUsage{API: &protocol.APIUsageEntry{RequestID: id}}
}

func llmUsage(id string) protocol.ReportedUsage {
	return protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{RequestID: id}}
}

func oversizedAPIUsage(id string) protocol.ReportedUsage {
	usage := apiUsage(id)
	usage.API.Trace = &apiattempt.APIExecutionTrace{
		RequestBody: &apiattempt.APIBodyCapture{Data: strings.Repeat("x", slimThresholdBytes+1024)},
	}
	return usage
}

func oversizedLLMUsage(id string) protocol.ReportedUsage {
	usage := llmUsage(id)
	usage.LLM.TraceData = strings.Repeat("x", slimThresholdBytes+1024)
	return usage
}

func TestGenericAPIUsageMetricsCountOnlyAPI(t *testing.T) {
	metrics := &recordingGenericAPIUsageMetrics{}
	s, err := OpenUsageStream(t.TempDir(), zap.NewNop(), metrics)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	ctx := t.Context()

	// 1. 两种用量都可能在写入时裁剪或丢弃，通用 API 指标只算 API。
	for _, usage := range []protocol.ReportedUsage{oversizedAPIUsage("slim-api"), oversizedLLMUsage("slim-llm")} {
		require.NoError(t, s.Publish(ctx, usage))
	}
	for range usagePublishConcurrency {
		s.publishSlots <- struct{}{}
	}
	for _, usage := range []protocol.ReportedUsage{apiUsage("busy-api"), llmUsage("busy-llm")} {
		require.NoError(t, s.Publish(ctx, usage))
	}
	require.EqualValues(t, 1, metrics.dropped.Load())
	require.EqualValues(t, 1, metrics.slimmed.Load())
	for range usagePublishConcurrency {
		<-s.publishSlots
	}

	// 2. 看板删除两类待重试用量时，通用 API 指标仍只计 API。
	deliveries, err := s.Fetch(ctx)
	require.NoError(t, err)
	require.Len(t, deliveries, 2)
	for _, delivery := range deliveries {
		require.NoError(t, delivery.Nak(time.Hour))
	}
	n, err := s.QueueOp(ctx, "drop", QueueOpTargets{QueueIDs: []string{"api:slim-api", "llm:slim-llm"}}, 0)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.EqualValues(t, 2, metrics.dropped.Load())
	snap, err := s.QueueSnapshot(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, snap.StoreDropped)
	require.EqualValues(t, 2, snap.RetryDropped)
	require.EqualValues(t, 1, snap.TraceSlimmed)
}
