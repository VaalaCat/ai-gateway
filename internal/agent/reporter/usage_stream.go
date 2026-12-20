package reporter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"
)

const (
	usageStreamName         = "USAGE"
	usageSubject            = "usage.entry"
	usageConsumerName       = "usage-uploader"
	usageMaxMemory          = 128 << 20
	usageMaxStore           = 1 << 30
	usageMaxAge             = 72 * time.Hour
	usageFetchMaxBytes      = 4 << 20
	usageFetchMaxItems      = usageFetchMaxBytes / usageMaxMsgSize
	usageMaxAckPending      = 4096
	usageAckWait            = 30 * time.Second
	usageOpenTimeout        = 5 * time.Second
	usageLocalTimeout       = time.Second
	usageFetchTimeout       = 250 * time.Millisecond
	usagePublishTimeout     = 25 * time.Millisecond
	usagePublishConcurrency = 4
)

// UsageStream 持有 agent 的本地文件流和持久拉取消费者。
type UsageStream struct {
	server       *server.Server
	conn         *nats.Conn
	jetStream    jetstream.JetStream
	stream       jetstream.Stream
	consumer     jetstream.Consumer
	logger       *zap.Logger
	metrics      GenericAPIUsageMetrics
	publishSlots chan struct{}
	closeOnce    sync.Once

	deliveryMu   sync.Mutex
	inflight     map[uint64]usageInFlight
	retries      map[uint64]usageRetry
	retryDropped uint64

	llmDropped atomic.Uint64
	apiDropped atomic.Uint64
	llmSlimmed atomic.Uint64
	apiSlimmed atomic.Uint64
}

// usageInFlight 记录流中一条用量当前的交付。
type usageInFlight struct {
	// consumerSequence 是当前交付的消费者序号。
	consumerSequence uint64
	// isAPI 表示这条用量来自通用 API。
	isAPI bool
}

// UsageDelivery 是本批收到的一条用量，连同流序号和本次投递的确认操作。
type UsageDelivery struct {
	Usage           protocol.ReportedUsage
	Sequence        uint64
	NumDelivered    uint64
	Attempts        int // 前几次上传失败的次数加上本次计划上传的一次。
	DegradeLevel    int
	StoredAt        time.Time
	Bytes           int
	Ack             func() error
	Nak             func(delay time.Duration) error
	InProgress      func() error
	postponeUpload  func(delay time.Duration) error
	replaceDegraded func(ctx context.Context, usage protocol.ReportedUsage, level int) (bool, error)
}

// OpenUsageStream 启动本地 NATS，在 dir 下的 jetstream/ 创建或复用用量流。
func OpenUsageStream(dir string, logger *zap.Logger, metrics ...GenericAPIUsageMetrics) (_ *UsageStream, err error) {
	// 1. 创建存储目录和仅接受进程内连接的 NATS 实例。
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create usage stream directory: %w", err)
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	srv, err := server.NewServer(&server.Options{
		JetStream:          true,
		DontListen:         true,
		NoSigs:             true,
		StoreDir:           dir,
		JetStreamMaxMemory: usageMaxMemory,
		JetStreamMaxStore:  usageMaxStore,
	})
	if err != nil {
		return nil, fmt.Errorf("create embedded usage NATS: %w", err)
	}
	s := &UsageStream{
		server:       srv,
		logger:       logger,
		publishSlots: make(chan struct{}, usagePublishConcurrency),
		inflight:     make(map[uint64]usageInFlight),
		retries:      make(map[uint64]usageRetry),
	}
	if len(metrics) > 0 {
		s.metrics = metrics[0]
	}
	ctx, cancel := context.WithTimeout(context.Background(), usageOpenTimeout)
	defer cancel()

	// 2. 等待无监听模式的 Start 返回；超时后在 Start 返回时关闭实例。
	started := make(chan struct{})
	go func() {
		srv.Start()
		select {
		case started <- struct{}{}:
		case <-ctx.Done():
			s.Close()
		}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		return nil, fmt.Errorf("start embedded usage NATS: %w", ctx.Err())
	}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	if !srv.ReadyForConnections(100 * time.Millisecond) {
		return nil, errors.New("start embedded usage NATS: JetStream is unavailable")
	}

	// 3. 进程内连接 NATS；连接断开时不重连、不缓存待发用量。
	s.conn, err = nats.Connect(nats.DefaultURL, nats.InProcessServer(srv), nats.NoReconnect(), nats.ReconnectBufSize(-1), nats.Timeout(usageLocalTimeout))
	if err != nil {
		return nil, fmt.Errorf("connect to embedded usage NATS: %w", err)
	}
	s.jetStream, err = jetstream.New(s.conn)
	if err != nil {
		return nil, fmt.Errorf("open usage JetStream client: %w", err)
	}

	// 4. 建立确认后删除的文件流，以及不限重投次数的持久消费者。
	s.stream, err = s.jetStream.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:        usageStreamName,
		Subjects:    []string{usageSubject},
		Storage:     jetstream.FileStorage,
		Retention:   jetstream.WorkQueuePolicy,
		Discard:     jetstream.DiscardOld,
		MaxBytes:    usageMaxStore,
		MaxAge:      usageMaxAge,
		MaxMsgSize:  usageMaxMsgSize,
		AllowMsgTTL: true,
	})
	if err != nil {
		return nil, fmt.Errorf("open usage stream: %w", err)
	}
	s.consumer, err = s.stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:            usageConsumerName,
		AckPolicy:          jetstream.AckExplicitPolicy,
		AckWait:            usageAckWait,
		MaxDeliver:         -1,
		MaxAckPending:      usageMaxAckPending,
		MaxRequestMaxBytes: usageFetchMaxBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("open usage consumer: %w", err)
	}
	// 5. 接收未确认用量被流删除的通知。
	if _, err = s.conn.Subscribe(server.JSAdvisoryConsumerMsgTerminatedPre+"."+usageStreamName+"."+usageConsumerName, s.removeTerminatedRetry); err != nil {
		return nil, fmt.Errorf("subscribe to usage stream removal: %w", err)
	}
	if err = s.conn.FlushWithContext(ctx); err != nil {
		return nil, fmt.Errorf("subscribe to usage stream removal: %w", err)
	}
	return s, nil
}

// Publish 编码用量并等待本地写入确认，失败时记录丢弃并返回 nil。
func (s *UsageStream) Publish(ctx context.Context, usage protocol.ReportedUsage) error {
	// 1. 只接收能立即开始编码的用量。
	select {
	case s.publishSlots <- struct{}{}:
		defer func() { <-s.publishSlots }()
	default:
		s.countUsageDropped(usage.IsAPI())
		s.logger.Warn("usage entry dropped, local publish busy", zap.String("request_id", usage.RequestID()))
		return nil
	}

	// 2. 编码用量，并在超限时按保留级别裁剪。
	dropMessage := "usage entry dropped, jetstream unavailable"
	var level int
	var err error
	if s.conn.IsClosed() {
		err = nats.ErrConnectionClosed
	} else {
		var body []byte
		body, level, err = encodeUsage(usage)
		switch {
		case errors.Is(err, ErrUsageTooLarge):
			dropMessage = "usage entry dropped, still over 1MiB after billing-only degrade"
		case err != nil:
			dropMessage = "usage entry dropped, encode failed"
		default:
			// 3. 限时写入本地文件流。
			publishCtx, cancel := context.WithTimeout(ctx, usagePublishTimeout)
			defer cancel()
			msg := nats.NewMsg(usageSubject)
			msg.Data = body
			if level != DegradeNone && len(body)+len("NATS/1.0\r\n"+usageDegradeHeader+": 3\r\n\r\n") <= usageMaxMsgSize {
				msg.Header.Set(usageDegradeHeader, strconv.Itoa(level))
			}
			_, err = s.jetStream.PublishMsg(publishCtx, msg, jetstream.WithRetryAttempts(0))
		}
	}

	// 4. 按用量类型记录丢弃或写入前的裁剪次数。
	if err != nil {
		s.countUsageDropped(usage.IsAPI())
		s.logger.Warn(dropMessage, zap.String("request_id", usage.RequestID()), zap.Error(err))
	} else if level != DegradeNone {
		s.countUsageSlimmed(usage.IsAPI())
	}
	return nil
}

func (s *UsageStream) countUsageDropped(api bool) {
	if api {
		s.apiDropped.Add(1)
		if s.metrics != nil {
			s.metrics.AddUsageDropped(1)
		}
	} else {
		s.llmDropped.Add(1)
	}
}

func (s *UsageStream) countUsageSlimmed(api bool) {
	if api {
		s.apiSlimmed.Add(1)
		if s.metrics != nil {
			s.metrics.AddTraceSlimmed(1)
		}
	} else {
		s.llmSlimmed.Add(1)
	}
}

// Fetch 限时拉取一批用量。尾部出错时，已拉取的用量仍随返回值交给调用方。
func (s *UsageStream) Fetch(ctx context.Context) ([]UsageDelivery, error) {
	// 1. 与管理操作互斥，按单条上限换算每批拉取条数。
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fetchCtx, cancel := context.WithTimeout(ctx, usageFetchTimeout)
	defer cancel()
	batch, err := s.consumer.Fetch(usageFetchMaxItems, jetstream.FetchContext(fetchCtx))
	if err != nil {
		return nil, err
	}

	// 2. 解码用量；重投用新的消费者序号接管原流序号。
	var deliveries []UsageDelivery
	for msg := range batch.Messages() {
		meta, err := msg.Metadata()
		if err != nil {
			s.logger.Warn("read usage delivery metadata failed", zap.Error(err))
			continue
		}
		var usage protocol.ReportedUsage
		if err := json.Unmarshal(msg.Data(), &usage); err != nil {
			s.logger.Warn("discard invalid usage message", zap.Uint64("sequence", meta.Sequence.Stream))
			if err := msg.Term(); err != nil {
				s.logger.Warn("terminate invalid usage message failed", zap.Uint64("sequence", meta.Sequence.Stream), zap.Error(err))
			}
			continue
		}
		sequence := meta.Sequence.Stream
		s.inflight[sequence] = usageInFlight{
			consumerSequence: meta.Sequence.Consumer,
			isAPI:            usage.IsAPI(),
		}
		deliveries = append(deliveries, s.newUsageDelivery(usage, msg, meta))
		delete(s.retries, sequence)
	}

	// 3. 正常拉取超时返回已收到的条目，其余错误与条目一并返回。
	err = batch.Error()
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout) {
		err = nil
	}
	return deliveries, err
}

// newUsageDelivery 组装本次投递及它的确认、退回和续期操作。
func (s *UsageStream) newUsageDelivery(usage protocol.ReportedUsage, msg jetstream.Msg, meta *jetstream.MsgMetadata) UsageDelivery {
	// 1. 读取持久化的裁剪级别、原入队时间和以前的失败次数。
	header := msg.Headers()
	degradeLevel, _ := strconv.Atoi(header.Get(usageDegradeHeader))
	priorAttempts, _ := strconv.Atoi(header.Get(usageAttemptsHeader))
	firstStoredAt, expiresAt := usageStoredTimes(meta.Timestamp, header)
	sequence := meta.Sequence.Stream
	consumerSequence := meta.Sequence.Consumer
	attempts := priorAttempts + 1
	if retry, ok := s.retries[sequence]; ok {
		attempts = retry.attempts + 1
	} else if !usage.IsAPI() {
		// 模型用量在缺少本机重试明细时，沿用消费者的重投次数。
		attempts = priorAttempts + int(meta.NumDelivered)
	}
	msgBytes := len(msg.Data())
	queueID := usage.QueueID()

	// 2. 只确认或退回当前交付；退回时记录定位信息。
	settle := func(ack bool, delay time.Duration, failedAttempts int) error {
		s.deliveryMu.Lock()
		defer s.deliveryMu.Unlock()
		if msg == nil {
			return jetstream.ErrMsgAlreadyAckd
		}
		defer func() { msg = nil }()
		if s.inflight[sequence].consumerSequence != consumerSequence {
			return nil
		}
		delete(s.inflight, sequence)
		ctx, cancel := context.WithTimeout(context.Background(), usageLocalTimeout)
		defer cancel()
		if ack {
			return msg.DoubleAck(ctx)
		}
		ackReply := msg.Reply()
		nak := fmt.Appendf(nil, `-NAK {"delay":%d}`, delay)
		if _, err := s.conn.RequestWithContext(ctx, ackReply, nak); err != nil {
			return err
		}
		s.rememberRetry(sequence, usageRetry{
			queueID:      queueID,
			bytes:        msgBytes,
			attempts:     failedAttempts,
			degradeLevel: degradeLevel,
			storedAt:     firstStoredAt,
			expiresAt:    expiresAt,
			nextAt:       time.Now().Add(delay),
			ackReply:     ackReply,
		})
		return nil
	}

	// 3. 返回当前投递数据和续期操作。
	return UsageDelivery{
		Usage:        usage,
		Sequence:     sequence,
		NumDelivered: meta.NumDelivered,
		Attempts:     attempts,
		DegradeLevel: degradeLevel,
		StoredAt:     firstStoredAt,
		Bytes:        msgBytes,
		Ack:          func() error { return settle(true, 0, 0) },
		Nak:          func(delay time.Duration) error { return settle(false, delay, attempts) },
		postponeUpload: func(delay time.Duration) error {
			return settle(false, delay, attempts-1)
		},
		InProgress: func() error {
			s.deliveryMu.Lock()
			defer s.deliveryMu.Unlock()
			if msg == nil || s.inflight[sequence].consumerSequence != consumerSequence {
				return nil
			}
			return msg.InProgress()
		},
		replaceDegraded: func(ctx context.Context, usage protocol.ReportedUsage, level int) (bool, error) {
			s.deliveryMu.Lock()
			defer s.deliveryMu.Unlock()
			if msg == nil || s.inflight[sequence].consumerSequence != consumerSequence {
				return false, nil
			}
			// 本次尚未尝试上传；新流序号继承之前的失败次数。
			retry := usageRetry{
				queueID:   queueID,
				attempts:  attempts - 1,
				storedAt:  firstStoredAt,
				expiresAt: expiresAt,
			}
			ctx, cancel := context.WithTimeout(ctx, usageLocalTimeout)
			defer cancel()
			ack, replacement, err := s.publishUsageReplacement(ctx, usage, retry, level, usageMaxAge)
			if err != nil || ack == nil {
				return false, err
			}
			s.rememberRetry(ack.Sequence, replacement)
			s.countUsageSlimmed(usage.IsAPI())
			delete(s.inflight, sequence)
			err = msg.DoubleAck(ctx)
			msg = nil
			return true, err
		},
	}
}

// Close 关闭客户端连接，再关闭本地 NATS 实例。
func (s *UsageStream) Close() {
	s.closeOnce.Do(func() {
		// 1. 关闭连接。
		if s.conn != nil {
			s.conn.Close()
		}
		// 2. 停止服务器并等待文件流退出。
		s.server.Shutdown()
		s.server.WaitForShutdown()
	})
}
