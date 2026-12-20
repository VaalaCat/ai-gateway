package reporter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"
)

const (
	usageAttemptsHeader    = "Usage-Attempts"
	usageDegradeHeader     = "Usage-Degrade"
	usageFirstStoredHeader = "Usage-First-Stored"
	usageBoardItems        = 50
)

// usageRetry 记录可在看板上管理的待重试用量。
type usageRetry struct {
	queueID      string
	bytes        int
	attempts     int
	degradeLevel int
	storedAt     time.Time
	expiresAt    time.Time
	nextAt       time.Time
	ackReply     string
}

// PendingCount 读取尚未确认的用量总数。
func (s *UsageStream) PendingCount(ctx context.Context) (int, error) {
	// 1. 读取流汇总，与看板读写流缓存的操作互斥。
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, usageLocalTimeout)
	defer cancel()
	info, err := s.stream.Info(ctx)
	if err != nil {
		return 0, fmt.Errorf("read usage stream: %w", err)
	}
	return int(info.State.Msgs), nil
}

// QueueSnapshot 汇总流中的新用量、待重试用量和上传中的用量。
func (s *UsageStream) QueueSnapshot(ctx context.Context) (QueueSnapshot, error) {
	// 1. 读取流的汇总信息并清理已离开流的序号。
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, usageLocalTimeout)
	defer cancel()
	info, err := s.stream.Info(ctx)
	if err != nil {
		return QueueSnapshot{}, fmt.Errorf("read usage stream: %w", err)
	}
	s.pruneRetries(info)

	// 2. 统计全部待重试项，按正文字节数返回前 50 条明细。
	snap := QueueSnapshot{
		Inflight:     len(s.inflight),
		StoreDropped: s.llmDropped.Load() + s.apiDropped.Load() - s.retryDropped,
		RetryDropped: s.retryDropped,
		TraceSlimmed: s.apiSlimmed.Load(),
	}
	for _, retry := range s.retries {
		usageType, requestID, _ := strings.Cut(retry.queueID, ":")
		item := QueueItemSnapshot{
			QueueID:      retry.queueID,
			RequestID:    requestID,
			UsageType:    usageType,
			Bytes:        retry.bytes,
			Attempts:     retry.attempts,
			DegradeLevel: retry.degradeLevel,
		}
		if !retry.nextAt.IsZero() {
			item.NextAt = retry.nextAt.Unix()
		}
		snap.Items = append(snap.Items, item)
		snap.RetryBytes += retry.bytes
		snap.OldestTs = minNonZero(snap.OldestTs, retry.storedAt.Unix())
	}
	slices.SortFunc(snap.Items, func(a, b QueueItemSnapshot) int {
		if a.Bytes == b.Bytes {
			return strings.Compare(a.QueueID, b.QueueID)
		}
		return b.Bytes - a.Bytes
	})
	snap.RetryLen = len(snap.Items)
	snap.Items = snap.Items[:min(len(snap.Items), usageBoardItems)]

	// 3. 从流的总数扣掉重试和在飞用量，保留文件流的总字节数。
	snap.Inflight = min(snap.Inflight, max(0, int(info.State.Msgs)-snap.RetryLen))
	snap.StoreLen = max(0, int(info.State.Msgs)-snap.RetryLen-snap.Inflight)
	snap.StoreBytes = max(0, int(info.State.Bytes)-snap.RetryBytes)
	if info.State.Msgs != 0 {
		snap.OldestTs = minNonZero(snap.OldestTs, info.State.FirstTime.Unix())
	}
	return snap, nil
}

// QueueOp 按看板指定的身份立即重投、裁剪或删除待重试用量。
func (s *UsageStream) QueueOp(ctx context.Context, op string, targets QueueOpTargets, level int) (int, error) {
	// 1. 校验操作，按类型区分 LLM 和通用 API 的请求 ID。
	ids := targets.typedQueueIDs()
	switch op {
	case "retry_now":
	case "drop":
		if len(ids) == 0 {
			return 0, errors.New("drop requires explicit queue_ids or request_ids")
		}
	case "degrade":
		if level != DegradeStripTrace && level != DegradeBillingOnly {
			return 0, fmt.Errorf("invalid degrade level %d", level)
		}
	default:
		return 0, fmt.Errorf("unknown queue op %q", op)
	}
	queueIDs := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		queueIDs[id] = struct{}{}
	}

	// 2. 与拉取和确认互斥，取出本次选中的待重试序号。
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, usageLocalTimeout)
	defer cancel()
	info, err := s.stream.Info(ctx)
	if err != nil {
		return 0, fmt.Errorf("read usage stream: %w", err)
	}
	s.pruneRetries(info)
	var sequences []uint64
	for sequence, retry := range s.retries {
		if _, selected := queueIDs[retry.queueID]; selected || ids == nil {
			sequences = append(sequences, sequence)
		}
	}
	slices.Sort(sequences)

	// 3. 按流序号执行操作。重试通过同一消费者重投，裁剪写入确认后才删除旧序号。
	affected := 0
	for _, sequence := range sequences {
		retry := s.retries[sequence]
		if op == "retry_now" {
			if retry.nextAt.IsZero() {
				continue
			}
			if _, err := s.conn.RequestWithContext(ctx, retry.ackReply, server.AckNak); err != nil {
				return affected, fmt.Errorf("retry usage %d: %w", sequence, err)
			}
			retry.nextAt = time.Time{}
			s.retries[sequence] = retry
			affected++
			continue
		}
		var replacement *jetstream.PubAck
		if op == "degrade" {
			if level <= retry.degradeLevel {
				continue
			}
			replacement, retry, err = s.publishDegradedUsage(ctx, sequence, retry, level, info.Config.MaxAge)
			if errors.Is(err, jetstream.ErrMsgNotFound) {
				s.dropRetry(sequence)
				continue
			}
			if err != nil {
				return affected, fmt.Errorf("replace usage %d: %w", sequence, err)
			}
			if replacement == nil {
				continue
			}
		}
		if err := s.stream.DeleteMsg(ctx, sequence); err != nil {
			// 写入期间流可能已经淘汰旧记录。
			if _, readErr := s.stream.GetMsg(ctx, sequence); !errors.Is(readErr, jetstream.ErrMsgNotFound) {
				return affected, fmt.Errorf("delete usage %d: %w", sequence, err)
			}
			if replacement == nil {
				s.dropRetry(sequence)
				continue
			}
		}
		if replacement != nil {
			delete(s.retries, sequence)
			s.rememberRetry(replacement.Sequence, retry)
			s.countUsageSlimmed(strings.HasPrefix(retry.queueID, "api:"))
		} else {
			s.dropRetry(sequence)
			s.logger.Error("usage entry dropped by operator", zap.String("queue_id", retry.queueID), zap.Uint64("sequence", sequence))
		}
		affected++
	}
	return affected, nil
}

// publishDegradedUsage 按原序号取回用量，写入拥有同一入队时间和失败次数的裁剪版。
func (s *UsageStream) publishDegradedUsage(ctx context.Context, sequence uint64, retry usageRetry, level int, maxAge time.Duration) (*jetstream.PubAck, usageRetry, error) {
	// 1. 读取原件和首次入队时间，算出剩余寿命。
	old, err := s.stream.GetMsg(ctx, sequence)
	if err != nil {
		return nil, retry, err
	}
	retry.storedAt, retry.expiresAt = usageStoredTimes(old.Time, old.Header)

	// 2. 读取用量正文并发布裁剪版。
	var usage protocol.ReportedUsage
	if err := json.Unmarshal(old.Data, &usage); err != nil {
		return nil, retry, err
	}
	applyUsageDegrade(&usage, level)
	return s.publishUsageReplacement(ctx, usage, retry, level, maxAge)
}

// publishUsageReplacement 写入裁剪后的用量，沿用首次入队时间和失败次数。
func (s *UsageStream) publishUsageReplacement(ctx context.Context, usage protocol.ReportedUsage, retry usageRetry, level int, maxAge time.Duration) (*jetstream.PubAck, usageRetry, error) {
	// 1. 使用原件剩余寿命，向下取整到秒。
	deadline := retry.storedAt.Add(maxAge)
	if !retry.expiresAt.IsZero() && retry.expiresAt.Before(deadline) {
		deadline = retry.expiresAt
	}
	publishAt := time.Now()
	ttl := deadline.Sub(publishAt).Truncate(time.Second)
	if ttl < time.Second {
		return nil, retry, nil
	}

	// 2. 写入正文和继承的重试信息。
	msg := nats.NewMsg(usageSubject)
	body, err := json.Marshal(usage)
	if err != nil {
		return nil, retry, err
	}
	msg.Data = body
	msg.Header.Set(usageFirstStoredHeader, strconv.FormatInt(retry.storedAt.UnixNano(), 10))
	msg.Header.Set(usageAttemptsHeader, strconv.Itoa(retry.attempts))
	msg.Header.Set(usageDegradeHeader, strconv.Itoa(level))
	pubAck, err := s.jetStream.PublishMsg(ctx, msg, jetstream.WithMsgTTL(ttl), jetstream.WithRetryAttempts(0))
	if err != nil {
		return nil, retry, err
	}
	// 3. 更新裁剪版对应的看板明细。
	retry.bytes = len(msg.Data)
	retry.degradeLevel = level
	retry.expiresAt = publishAt.Add(ttl)
	retry.nextAt = time.Time{}
	retry.ackReply = ""
	return pubAck, retry, nil
}

// usageStoredTimes 读取用量首次入队时间和单条到期时间。
func usageStoredTimes(storedAt time.Time, header nats.Header) (firstStoredAt, expiresAt time.Time) {
	// 1. 裁剪版的首次入队时间和单条寿命随消息存盘。
	firstStoredAt = storedAt
	if firstStoredUnix, err := strconv.ParseInt(header.Get(usageFirstStoredHeader), 10, 64); err == nil {
		firstStoredAt = time.Unix(0, firstStoredUnix)
	}
	if ttl, err := time.ParseDuration(header.Get(jetstream.MsgTTLHeader)); err == nil {
		expiresAt = storedAt.Add(ttl)
	}
	return firstStoredAt, expiresAt
}

// rememberRetry 按消费者未确认上限保留待重试用量的位置。
func (s *UsageStream) rememberRetry(sequence uint64, retry usageRetry) {
	// 1. 满时移除最老的定位信息；正文仍由流管理。
	if len(s.retries) == usageMaxAckPending {
		oldest := sequence
		for seq := range s.retries {
			oldest = min(seq, oldest)
		}
		if oldest == sequence {
			return
		}
		delete(s.retries, oldest)
	}
	s.retries[sequence] = retry
}

// pruneRetries 清除已低于流首序号或超过保留时间的重试项。
func (s *UsageStream) pruneRetries(info *jetstream.StreamInfo) {
	// 1. 通过流汇总信息清掉旧序号，以及已经离开流的上传中计数。
	now := time.Now()
	for sequence, retry := range s.retries {
		if sequence < info.State.FirstSeq || now.Sub(retry.storedAt) >= info.Config.MaxAge ||
			(!retry.expiresAt.IsZero() && !now.Before(retry.expiresAt)) {
			s.dropRetry(sequence)
		}
	}
	for sequence, delivery := range s.inflight {
		if sequence < info.State.FirstSeq {
			delete(s.inflight, sequence)
			s.countRetryDrop(delivery.isAPI)
		}
	}
}

// removeTerminatedRetry 清除流已删除的未确认用量。
func (s *UsageStream) removeTerminatedRetry(msg *nats.Msg) {
	// 1. 用 NATS 通知里的流序号清除看板记录。
	var advisory server.JSConsumerDeliveryTerminatedAdvisory
	if json.Unmarshal(msg.Data, &advisory) != nil {
		return
	}
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	if delivery, uploading := s.inflight[advisory.StreamSeq]; uploading {
		delete(s.inflight, advisory.StreamSeq)
		s.countRetryDrop(delivery.isAPI)
	}
	s.dropRetry(advisory.StreamSeq)
}

// dropRetry 去掉待重试项并按用量类型计一次丢弃。
func (s *UsageStream) dropRetry(sequence uint64) {
	// 1. 只有索引仍在时才归因并计数。
	retry, ok := s.retries[sequence]
	if !ok {
		return
	}
	delete(s.retries, sequence)
	s.countRetryDrop(strings.HasPrefix(retry.queueID, "api:"))
}

// countRetryDrop 按用量类型累计流移除的待重试或在飞用量。
func (s *UsageStream) countRetryDrop(api bool) {
	// 1. 累计已识别的丢弃用量。
	s.retryDropped++
	s.countUsageDropped(api)
}
