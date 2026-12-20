package reporter

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/eventbus"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type subscribeErrorBus struct {
	app.EventBus
	err error
}
type delayedUsageBus struct {
	base         *eventbus.MemoryBus
	mu           sync.Mutex
	handler      eventbus.EventHandler
	snapshotted  chan struct{}
	release      chan struct{}
	snapshotOnce sync.Once
}

type delayedUsageSubscription struct {
	bus  *delayedUsageBus
	once sync.Once
}

func (s *delayedUsageSubscription) Unsubscribe() error {
	s.once.Do(func() {
		s.bus.mu.Lock()
		s.bus.handler = nil
		s.bus.mu.Unlock()
	})
	return nil
}

func newDelayedUsageBus() *delayedUsageBus {
	return &delayedUsageBus{
		base: eventbus.NewMemoryBus(), snapshotted: make(chan struct{}), release: make(chan struct{}),
	}
}

func (b *delayedUsageBus) Publish(ctx context.Context, event eventbus.Event) error {
	if event.Topic != events.UsageCompletedTopic.Value() {
		return b.base.Publish(ctx, event)
	}
	b.mu.Lock()
	handler := b.handler
	b.mu.Unlock()
	b.snapshotOnce.Do(func() { close(b.snapshotted) })
	<-b.release
	if handler == nil {
		return nil
	}
	return handler(ctx, event)
}

func (b *delayedUsageBus) Subscribe(topic string, handler eventbus.EventHandler) (eventbus.Subscription, error) {
	if topic != events.UsageCompletedTopic.Value() {
		return b.base.Subscribe(topic, handler)
	}
	b.mu.Lock()
	b.handler = handler
	b.mu.Unlock()
	return &delayedUsageSubscription{bus: b}, nil
}

func (b *delayedUsageBus) SubscribePattern(pattern string, handler eventbus.EventHandler) (eventbus.Subscription, error) {
	return b.base.SubscribePattern(pattern, handler)
}

func (b *delayedUsageBus) Close() error { return b.base.Close() }
func (b *subscribeErrorBus) Subscribe(string, eventbus.EventHandler) (eventbus.Subscription, error) {
	return nil, b.err
}

func TestReporterStartReturnsUsageSubscriptionError(t *testing.T) {
	stream := openTestUsageStream(t, zap.NewNop())
	u := testUploader(t, UploaderConfig{Stream: stream, MasterURL: "http://127.0.0.1:1"})
	subscribeErr := errors.New("subscribe failed")
	r := New(&subscribeErrorBus{err: subscribeErr}, zap.NewNop(), stream, u)
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	require.ErrorIs(t, r.Start(t.Context()), subscribeErr)
	require.ErrorIs(t, r.Start(t.Context()), subscribeErr)
}

func TestReporterEnqueueAPILifecycleAndDelivery(t *testing.T) {
	reports := make(chan protocol.UsageReport, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		reports <- decodeAndAcceptReport(t, w, req)
	}))
	t.Cleanup(srv.Close)
	stream := openTestUsageStream(t, zap.NewNop())
	u := testUploader(t, UploaderConfig{
		Stream:                  stream,
		MasterURL:               srv.URL,
		BatchMax:                4,
		SupportsGenericAPIUsage: func() bool { return true },
	})
	bus := eventbus.NewMemoryBus()
	r := New(bus, zap.NewNop(), stream, u)
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	require.ErrorIs(t, r.EnqueueAPI(protocol.APIUsageEntry{RequestID: "too-soon"}), ErrReporterNotStarted)
	require.NoError(t, r.Start(t.Context()))
	r.SetClient(nil)
	require.True(t, r.AcceptsAPIUsage())
	require.NoError(t, events.PublishUsageCompleted(t.Context(), bus, entry("same")))
	require.NoError(t, r.EnqueueAPI(protocol.APIUsageEntry{RequestID: "same"}))

	var logs []protocol.UsageLogEntry
	var apiRequests []protocol.APIUsageEntry
	for len(logs)+len(apiRequests) < 2 {
		select {
		case report := <-reports:
			logs = append(logs, report.Logs...)
			apiRequests = append(apiRequests, report.APIRequests...)
		case <-time.After(2 * time.Second):
			t.Fatal("expected model and API usage reports")
		}
	}
	require.Len(t, logs, 1)
	require.Len(t, apiRequests, 1)
	require.Equal(t, "same", logs[0].RequestID)
	require.Equal(t, "same", apiRequests[0].RequestID)
	require.NotZero(t, logs[0].Timestamp)
	require.NotZero(t, apiRequests[0].Timestamp)
	waitUsageStreamMsgs(t, stream, 0)
	require.NoError(t, r.Close(t.Context()))
	require.False(t, r.AcceptsAPIUsage())
	require.ErrorIs(t, r.EnqueueAPI(protocol.APIUsageEntry{RequestID: "too-late"}), ErrReporterClosing)
	require.NoError(t, events.PublishUsageCompleted(t.Context(), bus, entry("unsubscribed")))
}

func TestReporterSnapshottedCallbackLosesCloseAdmission(t *testing.T) {
	stream := openTestUsageStream(t, zap.NewNop())
	u := testUploader(t, UploaderConfig{Stream: stream, MasterURL: "http://127.0.0.1:1"})
	bus := newDelayedUsageBus()
	r := New(bus, zap.NewNop(), stream, u)
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	require.NoError(t, r.Start(t.Context()))
	publishDone := make(chan error, 1)
	go func() { publishDone <- events.PublishUsageCompleted(t.Context(), bus, entry("late")) }()
	<-bus.snapshotted
	err := r.Close(t.Context())
	close(bus.release)
	require.NoError(t, err)
	require.ErrorIs(t, <-publishDone, ErrReporterClosing)
}

func TestReporterCloseDeadlineReturnsBeforeOwnerJoinsAcceptedCallback(t *testing.T) {
	// 1. 暂停正在结束的丢弃回调，验证流关闭会等它返回。
	logged := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	releasePublish := func() { once.Do(func() { close(release) }) }
	defer releasePublish()
	logger := zap.NewNop().WithOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core {
		return zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(io.Discard), zap.WarnLevel)
	}), zap.Hooks(func(zapcore.Entry) error {
		close(logged)
		<-release
		return nil
	}))
	stream := openTestUsageStream(t, logger)
	for range usagePublishConcurrency {
		stream.publishSlots <- struct{}{}
	}
	u := testUploader(t, UploaderConfig{Stream: stream, MasterURL: "http://127.0.0.1:1"})
	bus := eventbus.NewMemoryBus()
	r := New(bus, logger, stream, u)
	require.NoError(t, r.Start(t.Context()))
	published := make(chan error, 1)
	go func() { published <- r.EnqueueAPI(protocol.APIUsageEntry{RequestID: "busy"}) }()
	select {
	case <-logged:
	case <-time.After(time.Second):
		t.Fatal("publish did not enter warning")
	}

	// 2. 关停调用超时后仍保留文件流；放行回调后才发布 Done。
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, r.Close(ctx), context.DeadlineExceeded)
	select {
	case <-r.Done():
		t.Fatal("Reporter.Done closed while an admitted publish was still working")
	default:
	}
	_, err := stream.PendingCount(t.Context())
	require.NoError(t, err)
	releasePublish()
	require.NoError(t, <-published)
	require.NoError(t, r.Close(t.Context()))
	_, err = stream.PendingCount(t.Context())
	require.Error(t, err)
}
