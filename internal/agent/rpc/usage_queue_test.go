package rpc

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/agent/reporter"
	"github.com/VaalaCat/ai-gateway/internal/pkg/eventbus"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"go.uber.org/zap"
)

func newTestReporter(t *testing.T) (*reporter.Reporter, *reporter.UsageStream) {
	t.Helper()
	stream, err := reporter.OpenUsageStream(t.TempDir(), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stream.Close)
	up, err := reporter.NewUsageUploader(reporter.UploaderConfig{
		Stream:        stream,
		MasterURL:     "http://127.0.0.1:1", // Invalid URL; not used in these tests
		AgentID:       "agent-t",
		Secret:        "sec-t",
		FlushInterval: 20 * time.Millisecond,
		BatchMax:      10,
		BackoffMaxSec: func() int { return 1 },
		Logger:        zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	bus := eventbus.NewMemoryBus()
	rep := reporter.New(bus, zap.NewNop(), stream, up)
	t.Cleanup(func() { _ = rep.Close(context.Background()) })
	return rep, stream
}

func TestHandleUsageQueue_ReporterNil(t *testing.T) {
	_, err := HandleUsageQueue(t.Context(), nil)
	if err == nil {
		t.Fatal("want error when reporter is nil")
	}
	if err.Error() != "reporter not ready" {
		t.Fatalf("error = %q, want 'reporter not ready'", err.Error())
	}
}

func TestHandleUsageQueueWithoutStream(t *testing.T) {
	logger := zap.NewNop()
	uploader, err := reporter.NewUsageUploader(reporter.UploaderConfig{
		MasterURL: "http://127.0.0.1:1",
		Logger:    logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	rep := reporter.New(eventbus.NewMemoryBus(), logger, nil, uploader)
	t.Cleanup(func() { _ = rep.Close(context.Background()) })
	if err := rep.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !rep.AcceptsAPIUsage() {
		t.Fatal("forwarding must remain enabled without a usage stream")
	}
	_, opErr := HandleUsageQueueOp(t.Context(), rep, json.RawMessage(`{"op":"retry_now"}`))
	if got, err := HandleUsageQueue(t.Context(), rep); err == nil || opErr == nil || err.Error() != opErr.Error() {
		t.Fatalf("QueueSnapshot = %v (%v), want same unavailable error as QueueOp (%v)", got, err, opErr)
	}
}

func TestHandleUsageQueueOp_ReporterNil(t *testing.T) {
	_, err := HandleUsageQueueOp(t.Context(), nil, json.RawMessage("{}"))
	if err == nil {
		t.Fatal("want error when reporter is nil")
	}
	if err.Error() != "reporter not ready" {
		t.Fatalf("error = %q, want 'reporter not ready'", err.Error())
	}
}

func TestHandleUsageQueueOp_InvalidParams(t *testing.T) {
	r, _ := newTestReporter(t)
	_, err := HandleUsageQueueOp(t.Context(), r, json.RawMessage("not-json"))
	if err == nil {
		t.Fatal("want error for invalid JSON params")
	}
}

func TestHandleUsageQueue_HappyPath(t *testing.T) {
	r, stream := newTestReporter(t)
	if err := stream.Publish(t.Context(), protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{RequestID: "e1", Timestamp: 100}}); err != nil {
		t.Fatal(err)
	}

	snap, err := HandleUsageQueue(t.Context(), r)
	if err != nil {
		t.Fatalf("HandleUsageQueue error: %v", err)
	}
	qs, ok := snap.(reporter.QueueSnapshot)
	if !ok {
		t.Fatalf("want reporter.QueueSnapshot, got %T", snap)
	}
	if qs.StoreLen != 1 {
		t.Fatalf("StoreLen = %d, want 1", qs.StoreLen)
	}
}

func TestHandleUsageQueueOpTypedTargets(t *testing.T) {
	// 1. 两类用量共享同一个业务 ID，均已进入退避。
	r, stream := newTestReporter(t)
	for _, usage := range []protocol.ReportedUsage{
		{LLM: &protocol.UsageLogEntry{RequestID: "shared"}},
		{API: &protocol.APIUsageEntry{RequestID: "shared"}},
	} {
		if err := stream.Publish(t.Context(), usage); err != nil {
			t.Fatal(err)
		}
	}
	deliveries, err := stream.Fetch(t.Context())
	if err != nil || len(deliveries) != 2 {
		t.Fatalf("fetch %d deliveries: %v", len(deliveries), err)
	}
	for _, delivery := range deliveries {
		if err := delivery.Nak(time.Hour); err != nil {
			t.Fatal(err)
		}
	}

	// 2. 空列表不操作、旧 ID 只删 LLM、不传 ID 重投剩下的 API。
	steps := []struct {
		params string
		want   int
	}{
		{`{"op":"retry_now","queue_ids":[]}`, 0},
		{`{"op":"drop","request_ids":["shared"]}`, 1},
		{`{"op":"retry_now"}`, 1},
	}
	for _, step := range steps {
		got, err := HandleUsageQueueOp(t.Context(), r, json.RawMessage(step.params))
		if err != nil || got != (UsageQueueOpResult{Affected: step.want}) {
			t.Fatalf("%s: got %+v (%v), want affected=%d", step.params, got, err, step.want)
		}
	}
	redeliveries, err := stream.Fetch(t.Context())
	if err != nil || len(redeliveries) != 1 || redeliveries[0].Usage.QueueID() != "api:shared" {
		t.Fatalf("redelivery = %+v (%v), want only api:shared", redeliveries, err)
	}
	if err := redeliveries[0].Ack(); err != nil {
		t.Fatal(err)
	}
}
