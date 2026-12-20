// internal/agent/reporter/reporter.go
package reporter

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/eventbus"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/sourcegraph/conc"
	"go.uber.org/zap"
)

var _ app.Reporter = (*Reporter)(nil)

var ErrReporterClosing = errors.New("reporter: closing")
var ErrReporterNotStarted = errors.New("reporter: not started")

// Reporter 将模型和通用 API 用量写入本地流，并管理上传器和文件流的生命周期。
type Reporter struct {
	bus                  app.EventBus
	logger               *zap.Logger
	stream               *UsageStream
	uploader             *UsageUploader
	stopPulling          context.CancelFunc
	cancelUpload         context.CancelFunc
	usageSub             eventbus.Subscription
	mu                   sync.Mutex
	workers              conc.WaitGroup
	started              bool
	running              bool
	startDone            chan struct{}
	startErr             error
	closing              bool
	usageCallbacks       int
	usageChanged         chan struct{}
	closeOnce            sync.Once
	done                 chan struct{}
	activeWorkers        atomic.Int64
	droppedWithoutStream atomic.Uint64
}

// New 创建共用一个本地流的用量上报器。流不可用时仍接收用量事件。
func New(bus app.EventBus, logger *zap.Logger, stream *UsageStream, uploader *UsageUploader) *Reporter {
	// 1. 绑定用量入口、文件流和上传器。
	return &Reporter{
		bus:          bus,
		logger:       logger,
		stream:       stream,
		uploader:     uploader,
		done:         make(chan struct{}),
		usageChanged: make(chan struct{}, 1),
	}
}

// Start 订阅模型用量，有文件流时启动上传器。
func (r *Reporter) Start(ctx context.Context) error {
	// 1. 登记启动并共享首次启动的结果。
	if ctx == nil {
		return errors.New("reporter: nil start context")
	}
	r.mu.Lock()
	if r.started {
		done := r.startDone
		r.mu.Unlock()
		<-done
		r.mu.Lock()
		err := r.startErr
		r.mu.Unlock()
		return err
	}
	if r.closing {
		r.mu.Unlock()
		return ErrReporterClosing
	}
	r.started = true
	r.startDone = make(chan struct{})
	done := r.startDone
	r.mu.Unlock()

	// 2. 订阅模型用量。
	pullCtx, stopPulling := context.WithCancel(ctx)
	sub, err := events.SubscribeUsageCompleted(r.bus, func(ctx context.Context, entry protocol.UsageLogEntry) error {
		return r.appendUsage(ctx, entry)
	})
	if err != nil {
		stopPulling()
		err = fmt.Errorf("subscribe usage.completed: %w", err)
		r.finishStart(done, err)
		return err
	}

	// 3. 开放用量入口；文件流可用时启动上传。
	r.mu.Lock()
	if r.closing {
		r.mu.Unlock()
		_ = sub.Unsubscribe()
		stopPulling()
		err := ErrReporterClosing
		r.finishStart(done, err)
		return err
	}
	r.stopPulling = stopPulling
	r.usageSub = sub
	r.running = true
	if r.stream != nil {
		uploadCtx, cancelUpload := context.WithCancel(context.WithoutCancel(ctx))
		r.cancelUpload = cancelUpload
		r.activeWorkers.Add(1)
		r.workers.Go(func() {
			defer r.activeWorkers.Add(-1)
			r.uploader.Run(pullCtx, uploadCtx)
		})
	}
	r.startErr = nil
	r.mu.Unlock()
	close(done)
	return nil
}

// appendUsage 补齐时间戳并接收模型用量。
func (r *Reporter) appendUsage(ctx context.Context, entry protocol.UsageLogEntry) error {
	// 1. 补齐时间戳并将本次用量交给共同的发布入口。
	if entry.Timestamp == 0 {
		entry.Timestamp = time.Now().Unix()
	}
	return r.publishUsage(ctx, protocol.ReportedUsage{LLM: &entry})
}

// EnqueueAPI 补齐时间戳并接收通用 API 用量。
func (r *Reporter) EnqueueAPI(entry protocol.APIUsageEntry) error {
	// 1. 补齐时间戳并将本次用量交给共同的发布入口。
	if r == nil {
		return ErrReporterNotStarted
	}
	if entry.Timestamp == 0 {
		entry.Timestamp = time.Now().Unix()
	}
	return r.publishUsage(context.Background(), protocol.ReportedUsage{API: &entry})
}

// publishUsage 登记正在写入的用量，写入失败时记录丢弃。
func (r *Reporter) publishUsage(ctx context.Context, usage protocol.ReportedUsage) error {
	// 1. 登记已接收的回调，关停后不接收新写入。
	r.mu.Lock()
	if r.closing {
		r.mu.Unlock()
		return ErrReporterClosing
	}
	if usage.IsAPI() && !r.running {
		r.mu.Unlock()
		return ErrReporterNotStarted
	}
	r.usageCallbacks++
	r.mu.Unlock()
	defer r.finishUsageCallback()

	// 2. 写入文件流；打开流失败时仅记录丢弃。
	if r.stream != nil {
		return r.stream.Publish(context.WithoutCancel(ctx), usage)
	}
	dropped := r.droppedWithoutStream.Add(1)
	if usage.IsAPI() && r.uploader.cfg.Metrics != nil {
		r.uploader.cfg.Metrics.AddUsageDropped(1)
	}
	r.logger.Warn("usage entry dropped, jetstream unavailable", zap.String("request_id", usage.RequestID()), zap.Uint64("dropped", dropped))
	return nil
}

// AcceptsAPIUsage 是否仍接收通用 API 用量？
func (r *Reporter) AcceptsAPIUsage() bool {
	// 1. 检查用量入口是否已启动且尚未关闭。
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running && !r.closing
}

func (r *Reporter) finishUsageCallback() {
	r.mu.Lock()
	r.usageCallbacks--
	notify := r.usageCallbacks == 0
	r.mu.Unlock()
	if notify {
		select {
		case r.usageChanged <- struct{}{}:
		default:
		}
	}
}

func (r *Reporter) waitUsageCallbacks() {
	for {
		r.mu.Lock()
		active := r.usageCallbacks
		r.mu.Unlock()
		if active == 0 {
			return
		}
		<-r.usageChanged
	}
}

func (r *Reporter) finishStart(done chan struct{}, err error) {
	r.mu.Lock()
	r.startErr = err
	r.mu.Unlock()
	close(done)
}

// Stop 停止拉取和上传用量。
func (r *Reporter) Stop() {
	// 1. 停止拉取并取消当前上传。
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopPulling != nil {
		r.stopPulling()
	}
	if r.cancelUpload != nil {
		r.cancelUpload()
	}
}

// Close 停止接收用量，等已接收的写入和上传收尾，再关闭文件流。
func (r *Reporter) Close(ctx context.Context) error {
	if ctx == nil {
		return errors.New("reporter: nil close context")
	}
	r.closeOnce.Do(func() {
		// 1. 关闭用量入口，取消模型用量订阅。
		r.mu.Lock()
		r.closing = true
		startDone := r.startDone
		sub := r.usageSub
		r.mu.Unlock()
		if sub != nil {
			_ = sub.Unsubscribe()
		}
		go func() {
			// 2. 停止拉取，等待已接收的写入，并给当前批留出有限的上传时间。
			if startDone != nil {
				<-startDone
			}
			if r.stopPulling != nil {
				r.stopPulling()
			}
			if r.cancelUpload != nil {
				uploadDeadline, cancel := context.WithTimeout(ctx, 5*time.Second)
				stop := context.AfterFunc(uploadDeadline, r.cancelUpload)
				defer func() {
					stop()
					cancel()
					r.cancelUpload()
				}()
			}
			r.waitUsageCallbacks()
			r.workers.Wait()

			// 3. 关闭 HTTP 空闲连接和本地文件流。
			r.uploader.CloseIdleConnections()
			if r.stream != nil {
				r.stream.Close()
			}
			close(r.done)
		}()
	})

	// 4. 等待资源关闭，或将关停超时返回给调用方。
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// Done 返回上报器关闭完成的通知。
func (r *Reporter) Done() <-chan struct{} { return r.done }

func (r *Reporter) ResourceCount() int64 { return r.activeWorkers.Load() }

func (r *Reporter) ResourceCounts() app.ResourceCounts {
	r.mu.Lock()
	usageCallbacks := r.usageCallbacks
	r.mu.Unlock()
	counts := app.ResourceCounts{ReporterWorkers: r.activeWorkers.Load(), Inflight: int64(usageCallbacks)}
	if r.stream != nil {
		r.stream.deliveryMu.Lock()
		counts.Inflight += int64(len(r.stream.inflight))
		r.stream.deliveryMu.Unlock()
	}
	return counts
}

// SetClient 保留以满足 app.Reporter，上传不使用 WebSocket。
func (r *Reporter) SetClient(_ app.WSClient) {}

// PendingCount 读取心跳所需的未确认用量数。
func (r *Reporter) PendingCount() int {
	// 1. 读取单个流的汇总，流不可用时返回 0。
	if r.stream == nil {
		return 0
	}
	count, err := r.stream.PendingCount(context.Background())
	if err != nil {
		r.logger.Warn("read pending usage failed", zap.Error(err))
	}
	return count
}

// QueueItemSnapshot 是待重试用量的管理看板视图(见 QueueSnapshot.Items)。
type QueueItemSnapshot struct {
	RequestID    string `json:"request_id"`
	QueueID      string `json:"queue_id"`
	UsageType    string `json:"usage_type"`
	Bytes        int    `json:"bytes"`
	Attempts     int    `json:"attempts"`
	DegradeLevel int    `json:"degrade_level"`
	NextAt       int64  `json:"next_at"` // unix 秒
}

// QueueSnapshot 是 文件流的用量投递看板快照。
type QueueSnapshot struct {
	StoreLen      int                 `json:"store_len"`
	StoreBytes    int                 `json:"store_bytes"`
	RetryLen      int                 `json:"retry_len"`
	RetryBytes    int                 `json:"retry_bytes"`
	OldestTs      int64               `json:"oldest_ts"`       // 最早入队时间，0=空
	LastSuccessAt int64               `json:"last_success_at"` // 0=从未
	LastError     string              `json:"last_error"`
	Inflight      int                 `json:"inflight"`
	StoreDropped  uint64              `json:"store_dropped"`
	RetryDropped  uint64              `json:"retry_dropped"`
	TraceSlimmed  uint64              `json:"trace_slimmed"`
	Items         []QueueItemSnapshot `json:"items"` // 待重试用量按字节降序的前 50 条
}

// minNonZero 返回两个"0 表示空/不适用"的时间戳里较早的那个非零值——两者都是 0
// 才返回 0(两个队列都空)。
func minNonZero(a, b int64) int64 {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	case a < b:
		return a
	default:
		return b
	}
}

// QueueSnapshot 将文件流汇总与 HTTP 上传状态交给看板。
func (r *Reporter) QueueSnapshot(ctx context.Context) (QueueSnapshot, error) {
	// 1. 读取文件流中的待发、待重试和在飞用量。
	if r.stream == nil {
		return QueueSnapshot{}, errors.New("usage stream unavailable")
	}
	snapshot, err := r.stream.QueueSnapshot(ctx)
	if err != nil {
		return QueueSnapshot{}, err
	}

	// 2. 合入最近的 HTTP 上传结果。
	snapshot.LastSuccessAt = r.uploader.LastSuccessAt()
	snapshot.LastError = r.uploader.LastError()
	return snapshot, nil
}

// QueueOp 执行看板指定的重试、裁剪或删除。
func (r *Reporter) QueueOp(ctx context.Context, op string, targets QueueOpTargets, level int) (int, error) {
	// 1. 只操作当前打开的文件流。
	if r.stream == nil {
		return 0, errors.New("usage stream unavailable")
	}
	return r.stream.QueueOp(ctx, op, targets, level)
}

type QueueOpTargets struct {
	QueueIDs   []string
	RequestIDs []string
}

func (targets QueueOpTargets) typedQueueIDs() []string {
	if targets.QueueIDs == nil && targets.RequestIDs == nil {
		return nil
	}
	ids := make([]string, 0, len(targets.QueueIDs)+len(targets.RequestIDs))
	seen := make(map[string]struct{}, cap(ids))
	appendID := func(id string) {
		if _, exists := seen[id]; exists {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, id := range targets.QueueIDs {
		appendID(id)
	}
	for _, requestID := range targets.RequestIDs {
		appendID("llm:" + requestID)
	}
	return ids
}
