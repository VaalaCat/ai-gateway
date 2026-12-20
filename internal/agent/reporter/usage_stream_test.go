package reporter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// TestUsageStreamAckRemovesStoredMessage 检查确认删盘和未确认用量的重启续传。
func TestUsageStreamAckRemovesStoredMessage(t *testing.T) {
	// 1. 写入两种用量，拉取后只确认第一条。
	ctx := t.Context()
	dir := t.TempDir()
	s, err := OpenUsageStream(dir, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(s.Close)
	require.Nil(t, s.server.Addr())
	consumerCfg := s.consumer.CachedInfo().Config
	require.Equal(t, 30*time.Second, consumerCfg.AckWait)
	consumerCfg.AckWait = time.Second
	_, err = s.stream.UpdateConsumer(ctx, consumerCfg)
	require.NoError(t, err)
	llmUsage := protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{RequestID: "llm"}}
	apiUsage := protocol.ReportedUsage{API: &protocol.APIUsageEntry{RequestID: "api"}}
	require.NoError(t, s.Publish(ctx, llmUsage))
	require.NoError(t, s.Publish(ctx, apiUsage))
	batch, err := s.Fetch(ctx)
	require.NoError(t, err)
	require.Len(t, batch, 2)
	require.Equal(t, llmUsage, batch[0].Usage)
	require.Equal(t, apiUsage, batch[1].Usage)
	require.EqualValues(t, 1, batch[1].NumDelivered)
	pendingSeq := batch[1].Sequence
	require.NoError(t, batch[0].Ack())
	waitUsageStreamMsgs(t, s, 1)
	s.Close()

	// 2. 在同一目录重启，仍使用该消费者；到期后只重投未确认的用量。
	reopened, err := OpenUsageStream(dir, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(reopened.Close)
	_, err = reopened.stream.UpdateConsumer(ctx, consumerCfg)
	require.NoError(t, err)
	var redelivered []UsageDelivery
	deadline := time.Now().Add(3 * time.Second)
	for len(redelivered) == 0 && time.Now().Before(deadline) {
		redelivered, err = reopened.Fetch(ctx)
		require.NoError(t, err)
	}
	require.Len(t, redelivered, 1)
	require.Equal(t, apiUsage, redelivered[0].Usage)
	require.Equal(t, pendingSeq, redelivered[0].Sequence)
	require.EqualValues(t, 2, redelivered[0].NumDelivered)

	// 3. 确认末条后文件流清空，空拉取不报错。
	require.NoError(t, redelivered[0].Ack())
	waitUsageStreamMsgs(t, reopened, 0)
	batch, err = reopened.Fetch(ctx)
	require.NoError(t, err)
	require.Empty(t, batch)
}

// TestUsageStreamLimits 检查真实文件流的淘汰、过期和单条、单批大小。
func TestUsageStreamLimits(t *testing.T) {
	// 1. 缩小真实流的容量，验证只保留较新的用量。
	t.Run("discard oldest", func(t *testing.T) {
		s := openTestUsageStream(t, zap.NewNop())
		ctx := t.Context()
		cfg := s.stream.CachedInfo().Config
		cfg.MaxBytes = 1500
		_, err := s.jetStream.UpdateStream(ctx, cfg)
		require.NoError(t, err)
		for _, requestID := range []string{"old", "new"} {
			usage := protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{
				RequestID:    requestID,
				ErrorMessage: strings.Repeat("x", 560),
			}}
			require.NoError(t, s.Publish(ctx, usage))
			waitUsageStreamMsgs(t, s, 1)
		}
		batch, err := s.Fetch(ctx)
		require.NoError(t, err)
		require.Len(t, batch, 1)
		require.Equal(t, "new", batch[0].Usage.RequestID())
	})

	// 2. 缩短保留时间，验证未取件的旧用量被删除。
	t.Run("expire", func(t *testing.T) {
		s := openTestUsageStream(t, zap.NewNop())
		ctx := t.Context()
		cfg := s.stream.CachedInfo().Config
		cfg.MaxAge = 500 * time.Millisecond
		cfg.Duplicates = cfg.MaxAge
		_, err := s.jetStream.UpdateStream(ctx, cfg)
		require.NoError(t, err)
		usage := protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{RequestID: "expires"}}
		require.NoError(t, s.Publish(ctx, usage))
		info, err := s.stream.Info(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, info.State.Msgs)
		waitUsageStreamMsgs(t, s, 0)
		batch, err := s.Fetch(ctx)
		require.NoError(t, err)
		require.Empty(t, batch)
	})

	// 3. 写入五条恰好 1 MiB 的用量；第一次取 4 MiB，其余下一批到达。
	t.Run("one and four MiB", func(t *testing.T) {
		s := openTestUsageStream(t, zap.NewNop())
		ctx := t.Context()
		usage := protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{
			RequestID:    "entry-0",
			ErrorMessage: "x",
		}}
		body, _, err := encodeUsage(usage)
		require.NoError(t, err)
		usage.LLM.ErrorMessage = strings.Repeat("x", usageMaxMsgSize-len(body)+1)
		body, level, err := encodeUsage(usage)
		require.NoError(t, err)
		require.Equal(t, DegradeNone, level)
		require.Len(t, body, 1<<20)
		for idx := range 5 {
			usage.LLM.RequestID = fmt.Sprintf("entry-%d", idx)
			require.NoError(t, s.Publish(ctx, usage))
		}
		waitUsageStreamMsgs(t, s, 5)
		batch, err := s.Fetch(ctx)
		require.NoError(t, err)
		require.Len(t, batch, 4)
		var bytes int
		for idx, d := range batch {
			bytes += d.Bytes
			require.Equal(t, fmt.Sprintf("entry-%d", idx), d.Usage.RequestID())
			require.NoError(t, d.Ack())
		}
		require.Equal(t, 4<<20, bytes)
		batch, err = s.Fetch(ctx)
		require.NoError(t, err)
		require.Len(t, batch, 1)
		require.Equal(t, "entry-4", batch[0].Usage.RequestID())
		require.Equal(t, 1<<20, batch[0].Bytes)
		require.NoError(t, batch[0].Ack())
		waitUsageStreamMsgs(t, s, 0)
	})

	// 4. 超限用量先裁剪 trace；裁不动的用量记录丢弃，不入流。
	t.Run("slim or drop", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		s := openTestUsageStream(t, zap.New(core))
		ctx := t.Context()
		usage := protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{
			RequestID:    "trace",
			TraceData:    `"` + strings.Repeat("t", 1<<20) + `"`,
			PromptTokens: 11,
		}}
		require.NoError(t, s.Publish(ctx, usage))
		oversized := protocol.ReportedUsage{API: &protocol.APIUsageEntry{
			RequestID:    "oversized",
			ErrorMessage: strings.Repeat("x", 1<<20),
		}}
		require.NoError(t, s.Publish(ctx, oversized))
		batch, err := s.Fetch(ctx)
		require.NoError(t, err)
		require.Len(t, batch, 1)
		require.Equal(t, "trace", batch[0].Usage.RequestID())
		require.Empty(t, batch[0].Usage.LLM.TraceData)
		require.EqualValues(t, 11, batch[0].Usage.LLM.PromptTokens)
		require.EqualValues(t, 1, s.llmSlimmed.Load())
		require.EqualValues(t, 1, s.apiDropped.Load())
		require.Len(t, logs.FilterMessage("usage entry dropped, still over 1MiB after billing-only degrade").All(), 1)
	})
}

// TestUsageStreamUnavailable 检查目录错误和关停后写入不会阻塞代理。
func TestUsageStreamUnavailable(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ctx := t.Context()
	dir := t.TempDir()

	// 1. 普通文件挡住目录创建时返回错误；挡住 NATS 子目录时也释放服务器资源。
	blocker := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	s, err := OpenUsageStream(filepath.Join(blocker, "queue"), zap.NewNop())
	require.Error(t, err)
	require.Nil(t, s)
	jetStreamDir := filepath.Join(dir, "jetstream")
	require.NoError(t, os.WriteFile(jetStreamDir, nil, 0o600))
	s, err = OpenUsageStream(dir, zap.NewNop())
	require.Error(t, err)
	require.Nil(t, s)
	require.NoError(t, os.Remove(jetStreamDir))

	// 2. 关闭后发布只告警；同一目录重开没有积压。
	core, logs := observer.New(zap.WarnLevel)
	s, err = OpenUsageStream(dir, zap.New(core))
	require.NoError(t, err)
	s.Close()
	usage := protocol.ReportedUsage{API: &protocol.APIUsageEntry{RequestID: "closed"}}
	require.NoError(t, s.Publish(ctx, usage))
	require.EqualValues(t, 1, s.apiDropped.Load())
	require.EqualValues(t, 0, s.llmDropped.Load())
	warnings := logs.FilterMessage("usage entry dropped, jetstream unavailable").All()
	require.Len(t, warnings, 1)
	require.Equal(t, "closed", warnings[0].ContextMap()["request_id"])
	reopened, err := OpenUsageStream(dir, zap.NewNop())
	require.NoError(t, err)
	defer reopened.Close()
	batch, err := reopened.Fetch(ctx)
	require.NoError(t, err)
	require.Empty(t, batch)
}

// TestUsageStreamNakRedelivery 验证延迟退回、流序号和投递次数。
func TestUsageStreamNakRedelivery(t *testing.T) {
	// 1. 取件续期，退回并留下文件记录。
	s := openTestUsageStream(t, zap.NewNop())
	ctx := t.Context()
	usage := protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{RequestID: "retry"}}
	require.NoError(t, s.Publish(ctx, usage))
	batch, err := s.Fetch(ctx)
	require.NoError(t, err)
	require.Len(t, batch, 1)
	delivery := batch[0]
	require.NoError(t, delivery.InProgress())
	require.NoError(t, delivery.Nak(300*time.Millisecond))

	// 2. 退回延迟内取不到，延迟结束后以同一流序号再次交付。
	fetchCtx, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
	defer cancel()
	batch, err = s.Fetch(fetchCtx)
	require.NoError(t, err)
	require.Empty(t, batch)
	deadline := time.Now().Add(time.Second)
	for len(batch) == 0 && time.Now().Before(deadline) {
		batch, err = s.Fetch(ctx)
		require.NoError(t, err)
	}
	require.Len(t, batch, 1)
	require.Equal(t, delivery.Sequence, batch[0].Sequence)
	require.EqualValues(t, 2, batch[0].NumDelivered)
	require.NoError(t, batch[0].Ack())
	waitUsageStreamMsgs(t, s, 0)
}

// TestUsageStreamAckWaitRedelivery 验证同进程重投接管同一个流序号。
func TestUsageStreamAckWaitRedelivery(t *testing.T) {
	for _, settle := range []string{"ack", "nak"} {
		t.Run(settle, func(t *testing.T) {
			// 1. 取件后不确认、不退回、不续期。
			s := openTestUsageStream(t, zap.NewNop())
			ctx := t.Context()
			cfg := s.consumer.CachedInfo().Config
			cfg.AckWait = 500 * time.Millisecond
			_, err := s.stream.UpdateConsumer(ctx, cfg)
			require.NoError(t, err)
			require.NoError(t, s.Publish(ctx, protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{RequestID: "ack-wait"}}))
			first, err := s.Fetch(ctx)
			require.NoError(t, err)
			require.Len(t, first, 1)
			require.EqualValues(t, 1, first[0].NumDelivered)

			// 2. 等待同一消费者重新投递同一序号。
			var second []UsageDelivery
			deadline := time.Now().Add(2 * time.Second)
			for len(second) == 0 && time.Now().Before(deadline) {
				second, err = s.Fetch(ctx)
				require.NoError(t, err)
			}
			require.Len(t, second, 1)
			require.Equal(t, first[0].Sequence, second[0].Sequence)
			require.EqualValues(t, 2, second[0].NumDelivered)

			// 3. 旧回调不影响当前交付；当前交付确认后文件流清空。
			require.NoError(t, first[0].InProgress())
			if settle == "ack" {
				require.NoError(t, first[0].Ack())
			} else {
				require.NoError(t, first[0].Nak(time.Hour))
			}
			snapshot, err := s.QueueSnapshot(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, snapshot.Inflight)
			require.Zero(t, snapshot.RetryLen)
			require.NoError(t, second[0].Ack())
			waitUsageStreamMsgs(t, s, 0)
		})
	}
}

// TestUsageStreamConcurrentQueueReads 同时用心跳和看板读取真实流汇总。
func TestUsageStreamConcurrentQueueReads(t *testing.T) {
	// 1. 写入一条未确认的用量，由心跳和看板并发读取。
	s := openTestUsageStream(t, zap.NewNop())
	ctx := t.Context()
	require.NoError(t, s.Publish(ctx, llmUsage("pending")))
	start := make(chan struct{})
	var readers sync.WaitGroup
	readers.Go(func() {
		<-start
		for range 25 {
			pending, err := s.PendingCount(ctx)
			assert.NoError(t, err)
			assert.Equal(t, 1, pending)
		}
	})
	readers.Go(func() {
		<-start
		for range 25 {
			snapshot, err := s.QueueSnapshot(ctx)
			assert.NoError(t, err)
			assert.Equal(t, 1, snapshot.StoreLen)
		}
	})
	close(start)
	readers.Wait()
}

// openTestUsageStream 在独立目录打开文件流，并登记测试后的关闭操作。
func openTestUsageStream(t *testing.T, logger *zap.Logger) *UsageStream {
	// 1. 打开真实流并登记关闭。
	t.Helper()
	s, err := OpenUsageStream(t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	return s
}

// waitUsageStreamMsgs 等待文件流里的消息数等于 want。
func waitUsageStreamMsgs(t *testing.T, s *UsageStream, want uint64) {
	// 1. 轮询真实 StreamInfo，读取失败不计为存量为零。
	t.Helper()
	require.Eventually(t, func() bool {
		info, err := s.stream.Info(t.Context())
		return err == nil && info.State.Msgs == want
	}, 2*time.Second, 10*time.Millisecond, "expected %d stored messages", want)
}
