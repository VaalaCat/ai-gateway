package reporter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// TestUsageStreamRetryNowBypassesBackoff 验证立即重试按原序号进入同一消费者。
func TestUsageStreamRetryNowBypassesBackoff(t *testing.T) {
	// 1. 将两条退回磁盘，确认长退避期间不能自动取到。
	s := openTestUsageStream(t, zap.NewNop())
	ctx := t.Context()
	for _, id := range []string{"other", "target"} {
		require.NoError(t, s.Publish(ctx, protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{RequestID: id}}))
	}
	batch := fetchUsageForAdmin(t, s, 2)
	for _, delivery := range batch {
		require.NoError(t, delivery.Nak(5*time.Minute))
	}
	none, err := s.Fetch(ctx)
	require.NoError(t, err)
	require.Empty(t, none)

	// 2. 只请求第二条重投，第二次点击不再计数。
	target := QueueOpTargets{QueueIDs: []string{"llm:target"}}
	usageAdminOp(t, s, "retry_now", QueueOpTargets{QueueIDs: []string{}}, 0, 0)
	usageAdminOp(t, s, "retry_now", target, 0, 1)
	usageAdminOp(t, s, "retry_now", target, 0, 0)
	require.NoError(t, s.Publish(ctx, protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{RequestID: "new"}}))
	retried := fetchUsageForAdmin(t, s, 2)
	require.Equal(t, batch[1].Sequence, retried[0].Sequence)
	require.Equal(t, "llm:target", retried[0].Usage.QueueID())
	require.Equal(t, 2, retried[0].Attempts)
	require.Equal(t, "llm:new", retried[1].Usage.QueueID())
	waitUsageStreamMsgs(t, s, 3)

	// 3. 确认成功后才从磁盘删除；未指定身份可立即重试其余用量。
	for _, delivery := range retried {
		require.NoError(t, delivery.Ack())
	}
	waitUsageStreamMsgs(t, s, 1)
	usageAdminOp(t, s, "retry_now", QueueOpTargets{}, 0, 1)
	remaining := fetchUsageForAdmin(t, s, 1)
	require.Equal(t, batch[0].Sequence, remaining[0].Sequence)
	require.NoError(t, remaining[0].Ack())
	waitUsageStreamMsgs(t, s, 0)
}

// TestUsageStreamDegradeAndDropSurviveRestart 验证裁剪、删除、写失败与替换中断的磁盘结果。
func TestUsageStreamDegradeAndDropSurviveRestart(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		interrupt   bool
		wantCopies  int
		wantDropped int
	}{
		{
			name:        "replace and drop",
			wantCopies:  1,
			wantDropped: 1,
		},
		{
			name:        "interrupted after publish",
			interrupt:   true,
			wantCopies:  2,
			wantDropped: 1,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			// 1. 写入同业务 ID 的两种用量，留一条在飞并验证跳过。
			ctx := t.Context()
			dir := t.TempDir()
			core, auditLogs := observer.New(zap.ErrorLevel)
			s, err := OpenUsageStream(dir, zap.New(core))
			require.NoError(t, err)
			t.Cleanup(s.Close)
			cfg := s.stream.CachedInfo().Config
			cfg.MaxAge = 20 * time.Second
			cfg.Duplicates = cfg.MaxAge
			_, err = s.jetStream.UpdateStream(ctx, cfg)
			require.NoError(t, err)
			usage := protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{
				RequestID:    "same",
				Timestamp:    123,
				TraceData:    `"` + strings.Repeat("x", 300) + `"`,
				PromptTokens: 23,
			}}
			require.NoError(t, s.Publish(ctx, usage))
			require.NoError(t, s.Publish(ctx, protocol.ReportedUsage{API: &protocol.APIUsageEntry{RequestID: "same"}}))
			batch := fetchUsageForAdmin(t, s, 2)
			llmTarget := QueueOpTargets{RequestIDs: []string{"same"}}
			apiTarget := QueueOpTargets{QueueIDs: []string{"api:same", "api:same"}}
			usageAdminOp(t, s, "drop", llmTarget, 0, 0)
			usageAdminOp(t, s, "degrade", llmTarget, DegradeStripTrace, 0)
			usageAdminOp(t, s, "retry_now", llmTarget, 0, 0)
			require.NoError(t, batch[0].Nak(2*time.Second))
			require.NoError(t, batch[1].Nak(time.Hour))
			_, err = s.QueueOp(ctx, "drop", QueueOpTargets{}, 0)
			require.Error(t, err)
			_, err = s.QueueOp(ctx, "degrade", llmTarget, DegradeSlimBody)
			require.Error(t, err)
			usageAdminOp(t, s, "drop", apiTarget, 0, scenario.wantDropped)
			usageAdminOp(t, s, "drop", apiTarget, 0, 0)
			require.EqualValues(t, 1, s.apiDropped.Load())
			require.EqualValues(t, 0, s.llmDropped.Load())
			require.Len(t, auditLogs.FilterMessage("usage entry dropped by operator").All(), 1)

			// 2. 让 NATS 拒绝裁剪版写入，验证旧正文不丢。
			if !scenario.interrupt {
				blockedCfg := cfg
				blockedCfg.MaxMsgSize = 64
				_, err = s.jetStream.UpdateStream(ctx, blockedCfg)
				require.NoError(t, err)
				affected, err := s.QueueOp(ctx, "degrade", llmTarget, DegradeStripTrace)
				require.Error(t, err)
				require.Zero(t, affected)
				waitUsageStreamMsgs(t, s, 1)
				old, err := s.stream.GetMsg(ctx, batch[0].Sequence)
				require.NoError(t, err)
				require.Contains(t, string(old.Data), usage.LLM.TraceData[1:100])
				_, err = s.jetStream.UpdateStream(ctx, cfg)
				require.NoError(t, err)
			}

			// 3. 执行裁剪；中断用例只让确认写入后的删除失败。
			if scenario.interrupt {
				s.stream = usageStreamInterruptedDelete{Stream: s.stream}
				affected, err := s.QueueOp(ctx, "degrade", llmTarget, DegradeBillingOnly)
				require.ErrorContains(t, err, "interrupted delete")
				require.Zero(t, affected)
			} else {
				usageAdminOp(t, s, "degrade", llmTarget, DegradeBillingOnly, 1)
				usageAdminOp(t, s, "degrade", llmTarget, DegradeBillingOnly, 0)
				usageAdminOp(t, s, "degrade", llmTarget, DegradeStripTrace, 0)
				snap, err := s.QueueSnapshot(ctx)
				require.NoError(t, err)
				require.Len(t, snap.Items, 1)
				require.Equal(t, DegradeBillingOnly, snap.Items[0].DegradeLevel)
				require.Equal(t, 1, snap.Items[0].Attempts)
			}
			waitUsageStreamMsgs(t, s, uint64(scenario.wantCopies))
			s.Close()

			// 4. 重启读取真实磁盘，检查入队时间、TTL、失败次数以及裁剪后的账单。
			reopened, err := OpenUsageStream(dir, zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(reopened.Close)
			copies := fetchUsageForAdmin(t, reopened, scenario.wantCopies)
			var numDegraded int
			for _, delivery := range copies {
				require.Equal(t, "llm:same", delivery.Usage.QueueID())
				require.Equal(t, int64(123), delivery.Usage.Timestamp())
				require.EqualValues(t, 23, delivery.Usage.LLM.PromptTokens)
				require.Equal(t, 2, delivery.Attempts)
				require.True(t, delivery.StoredAt.Equal(batch[0].StoredAt))
				if delivery.Sequence != batch[0].Sequence {
					numDegraded++
					require.Empty(t, delivery.Usage.LLM.TraceData)
					require.Equal(t, DegradeBillingOnly, delivery.DegradeLevel)
					stored, err := reopened.stream.GetMsg(ctx, delivery.Sequence)
					require.NoError(t, err)
					ttl, err := time.ParseDuration(stored.Header.Get(jetstream.MsgTTLHeader))
					require.NoError(t, err)
					require.Greater(t, ttl, time.Second)
					require.True(t, !stored.Time.Add(ttl).After(batch[0].StoredAt.Add(cfg.MaxAge)))
				} else {
					require.NotEmpty(t, delivery.Usage.LLM.TraceData)
				}
				require.NoError(t, delivery.Ack())
			}
			require.Equal(t, 1, numDegraded)
			waitUsageStreamMsgs(t, reopened, 0)
		})
	}
}

type usageStreamInterruptedDelete struct{ jetstream.Stream }

func (s usageStreamInterruptedDelete) DeleteMsg(context.Context, uint64) error {
	return errors.New("interrupted delete")
}

// TestUsageStreamBoard 验证看板去重、字节数前 50 项和过期清理。
func TestUsageStreamBoard(t *testing.T) {
	// 1. 退回 55 条用量，其中一条重投再退回；另留一条上传中和一条新用量。
	s := openTestUsageStream(t, zap.NewNop())
	ctx := t.Context()
	cfg := s.stream.CachedInfo().Config
	cfg.MaxAge = 3 * time.Second
	cfg.Duplicates = cfg.MaxAge
	_, err := s.jetStream.UpdateStream(ctx, cfg)
	require.NoError(t, err)
	for i := range 56 {
		require.NoError(t, s.Publish(ctx, protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{
			RequestID:    fmt.Sprintf("item-%02d", i),
			ErrorMessage: strings.Repeat("x", i*10),
		}}))
	}
	var inflight UsageDelivery
	for i := 0; i < 56; i += usageFetchMaxItems {
		for j, delivery := range fetchUsageForAdmin(t, s, usageFetchMaxItems) {
			if i+j == 55 {
				inflight = delivery
				continue
			}
			require.NoError(t, delivery.Nak(time.Hour))
		}
	}
	usageAdminOp(t, s, "retry_now", QueueOpTargets{RequestIDs: []string{"item-54"}}, 0, 1)
	top := fetchUsageForAdmin(t, s, 1)
	require.NoError(t, top[0].Nak(time.Hour))
	require.NoError(t, s.Publish(ctx, protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{RequestID: "unfetched"}}))

	// 2. 看板按流中条数分组，不把重投算成新消息。
	snap, err := s.QueueSnapshot(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, snap.StoreLen)
	require.Equal(t, 1, snap.Inflight)
	require.Equal(t, 55, snap.RetryLen)
	pending, err := s.PendingCount(ctx)
	require.NoError(t, err)
	require.Equal(t, 57, pending)
	require.Len(t, snap.Items, 50)
	require.Equal(t, "llm:item-54", snap.Items[0].QueueID)
	require.Equal(t, 2, snap.Items[0].Attempts)
	require.Equal(t, "llm:item-05", snap.Items[49].QueueID)
	for i := 1; i < len(snap.Items); i++ {
		require.Greater(t, snap.Items[i-1].Bytes, snap.Items[i].Bytes)
	}
	require.NoError(t, inflight.Ack())

	// 3. 流过期后看板清除明细；无法查询流时返回错误。
	require.Eventually(t, func() bool {
		snap, err := s.QueueSnapshot(ctx)
		return err == nil && snap.StoreLen+snap.RetryLen+snap.Inflight == 0 && len(snap.Items) == 0 && snap.RetryDropped == 55
	}, 4*time.Second, 20*time.Millisecond)
	require.EqualValues(t, 55, s.llmDropped.Load())
	require.Zero(t, s.apiDropped.Load())
	s.Close()
	_, err = s.QueueSnapshot(ctx)
	require.Error(t, err)
}

// TestUsageStreamBoardRemovesExpiredReplacement 验证流中间的裁剪版过期后不留明细。
func TestUsageStreamBoardRemovesExpiredReplacement(t *testing.T) {
	// 1. 将单条短寿命的 API 用量退回，再发布寿命较长的普通用量。
	s := openTestUsageStream(t, zap.NewNop())
	ctx := t.Context()
	body, err := json.Marshal(protocol.ReportedUsage{API: &protocol.APIUsageEntry{RequestID: "short"}})
	require.NoError(t, err)
	_, err = s.jetStream.Publish(ctx, usageSubject, body, jetstream.WithMsgTTL(3*time.Second))
	require.NoError(t, err)
	batch := fetchUsageForAdmin(t, s, 1)
	require.NoError(t, batch[0].Nak(time.Hour))
	require.NoError(t, s.Publish(ctx, protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{RequestID: "first"}}))

	// 2. 裁剪版延续短寿命，未取件就过期；首尾新用量仍保留。
	usageAdminOp(t, s, "degrade", QueueOpTargets{QueueIDs: []string{"api:short"}}, DegradeStripTrace, 1)
	require.NoError(t, s.Publish(ctx, protocol.ReportedUsage{LLM: &protocol.UsageLogEntry{RequestID: "last"}}))
	waitUsageStreamMsgs(t, s, 3)
	snap, err := s.QueueSnapshot(ctx)
	require.NoError(t, err)
	require.Len(t, snap.Items, 1)
	require.Eventually(t, func() bool {
		pending, err := s.PendingCount(ctx)
		return err == nil && pending == 2
	}, 4*time.Second, 20*time.Millisecond)
	snap, err = s.QueueSnapshot(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, snap.StoreLen)
	require.Empty(t, snap.Items)
	require.EqualValues(t, 1, s.apiDropped.Load())
	require.Zero(t, s.llmDropped.Load())
}

// fetchUsageForAdmin 限时从同一消费者取回预期数量的用量。
func fetchUsageForAdmin(t *testing.T, s *UsageStream, want int) []UsageDelivery {
	// 1. 连续拉取，等待本次需要的全部条目。
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var deliveries []UsageDelivery
	for len(deliveries) < want && ctx.Err() == nil {
		batch, err := s.Fetch(ctx)
		require.NoError(t, err)
		deliveries = append(deliveries, batch...)
	}
	require.Len(t, deliveries, want)
	return deliveries
}

// usageAdminOp 执行一次看板操作并核对受影响条数。
func usageAdminOp(t *testing.T, s *UsageStream, op string, targets QueueOpTargets, level, want int) {
	// 1. 核对看板返回的操作结果。
	t.Helper()
	affected, err := s.QueueOp(t.Context(), op, targets, level)
	require.NoError(t, err)
	require.Equal(t, want, affected)
}
