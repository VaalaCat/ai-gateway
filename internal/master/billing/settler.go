package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	corebilling "github.com/VaalaCat/ai-gateway/internal/billing"

	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/logqueue"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/attemptproxy"
	"github.com/VaalaCat/ai-gateway/internal/pkg/deliveryqueue"
	"github.com/VaalaCat/ai-gateway/internal/pkg/events"
	"github.com/VaalaCat/ai-gateway/internal/pkg/metrics"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"go.uber.org/zap"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

var _ app.Settler = (*Settler)(nil)

type LogBatchQueue interface {
	Enqueue(logqueue.LogBatch) deliveryqueue.EnqueueResult
}

type noopLogBatchQueue struct{}

func (noopLogBatchQueue) Enqueue(logqueue.LogBatch) deliveryqueue.EnqueueResult {
	return deliveryqueue.EnqueueResult{Dropped: true, Error: "log queue is not configured"}
}

type AutoDisableTriggerHandler interface {
	DisableFromTriggers(context.Context, []attemptproxy.ChannelAutoDisableTrigger) error
}

type Settler struct {
	App          dao.AppProvider
	Bus          app.EventBus
	Logger       *zap.Logger
	LogQueue     LogBatchQueue
	AutoDisabler AutoDisableTriggerHandler
	coreFacts    bool
}

func NewSettler(application dao.AppProvider, bus app.EventBus, logger *zap.Logger) *Settler {
	return newSettler(application, bus, logger, noopLogBatchQueue{}, false)
}

// NewCoreFactSettler is the split-schema settler activated together with the
// log worker and strict dual-database startup in Task 3B.
func NewCoreFactSettler(application dao.AppProvider, bus app.EventBus, logger *zap.Logger, queue LogBatchQueue) *Settler {
	return newSettler(application, bus, logger, queue, true)
}

func newSettler(application dao.AppProvider, bus app.EventBus, logger *zap.Logger, queue LogBatchQueue, coreFacts bool) *Settler {
	if queue == nil {
		queue = noopLogBatchQueue{}
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Settler{
		App:       application,
		Bus:       bus,
		Logger:    logger,
		LogQueue:  queue,
		coreFacts: coreFacts,
	}
}

// Start subscribes to usage.reported events
func (s *Settler) Start() {
	events.SubscribeUsageReported(s.Bus, func(ctx context.Context, report protocol.UsageReport) error {
		s.Settle(ctx, report.AgentID, report.Logs)
		return nil
	})
}

// Settle is the void, fire-and-forget wrapper used by the legacy ws
// usage.reported subscriber: per-entry failures are logged inside
// SettleBatch and swallowed here, matching the async publish semantics
// (agent already got its ack before this runs).
func (s *Settler) Settle(ctx context.Context, agentID string, logs []protocol.UsageLogEntry) {
	// 已上报的异步用量独立于客户端请求取消。
	_ = s.SettleBatch(context.WithoutCancel(ctx), agentID, logs)
}

// SettleBatch 逐条结算并返回聚合错误;成功条目照常落库/扣费,失败条目计入返回值。
// 供同步摄取路径(HTTP ingest)用:调用方以非 nil 返回决定 5xx,让 agent 重试整批;
// 已成功条目靠 request_id 去重天然幂等,重试不会双计。
func (s *Settler) SettleBatch(ctx context.Context, agentID string, logs []protocol.UsageLogEntry) error {
	var errs []error
	for _, entry := range logs {
		if err := s.settleOne(ctx, agentID, entry); err != nil {
			s.Logger.Error("settle failed",
				zap.String("request_id", entry.RequestID), zap.Error(err))
			errs = append(errs, fmt.Errorf("request %s: %w", entry.RequestID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Settler) settleOne(ctx context.Context, agentID string, entry protocol.UsageLogEntry) error {
	daoCtx := dao.NewContextWithContext(s.App, ctx)
	q := dao.NewAdminQuery(daoCtx)
	// 1. 查模型价格，未配置时仍保留日志和实发管理用量。
	var mc models.ModelConfig
	if strings.TrimSpace(entry.ModelName) != "" {
		found, err := q.ModelConfig().GetByModelName(entry.ModelName)
		switch {
		case err == nil:
			mc = *found
		case errors.Is(err, gorm.ErrRecordNotFound):
			s.Logger.Warn("no pricing for model", zap.String("model", entry.ModelName))
		default:
			return err
		}
	}
	pricing := corebilling.Pricing{InputPrice: mc.InputPrice, OutputPrice: mc.OutputPrice, CacheReadPrice: mc.CacheReadPrice,
		CacheWritePrice: mc.CacheWritePrice, Free: entry.Free, PriceRatio: entry.PriceRatio, BYOK: entry.OwnerType == "private"}
	channelID := entry.ChannelID
	if pricing.BYOK {
		channelID = 0
		pricing.BYOKMode = q.Setting().LookupString(consts.SettingKeyBYOKBillingMode, consts.BYOKDefaultBillingMode)
		if pricing.BYOKMode == consts.BYOKBillingModeServiceFee {
			pricing.BYOKServiceFeeRatio = q.Setting().LookupFloat(consts.SettingKeyBYOKServiceFeeRatio, consts.BYOKDefaultServiceFeeRatioFloat)
		}
	}

	channelName, channelType := parseChannelSnapshot(entry.Other)
	executionAgentID := agentID
	if entry.ExecutionAgentID != nil {
		executionAgentID = *entry.ExecutionAgentID
	}

	log := models.UsageLog{
		UserID:             entry.UserID,
		TokenID:            entry.TokenID,
		ChannelID:          entry.ChannelID,
		PrivateChannelID:   entry.PrivateChannelID,
		OwnerType:          entry.OwnerType,
		AgentID:            executionAgentID,
		RouteSourceAgentID: entry.RouteSourceAgentID,
		AgentRouteID:       entry.AgentRouteID,
		AgentRoutePath:     entry.AgentRoutePath,
		ModelName:          entry.ModelName,
		CreatedAt:          entry.Timestamp,
		PromptTokens:       entry.PromptTokens,
		CompletionTokens:   entry.CompletionTokens,
		Free:               entry.Free,
		IsStream:           entry.IsStream,
		Duration:           entry.Duration,
		RequestID:          entry.RequestID,
		ClientIP:           entry.ClientIP,
		TokenName:          entry.TokenName,
		ChannelName:        channelName,
		ChannelType:        channelType,
		UpstreamModel:      entry.UpstreamModel,
		FirstResponseMs:    entry.FirstResponseMs,
		CacheReadTokens:    entry.CacheReadTokens,
		CacheWriteTokens:   entry.CacheWriteTokens,
		InboundProtocol:    entry.InboundProtocol,
		OutboundProtocol:   entry.OutboundProtocol,
		UseLegacy:          entry.UseLegacy,
		Status:             entry.Status,
		ErrorMessage:       entry.ErrorMessage,
		Other:              entry.Other,
		TokenSource:        entry.TokenSource,
		RoutingName:        entry.RoutingName,
		AffinityStatus:     entry.AffinityStatus,
		AffinityRecorded:   entry.AffinityRecorded,
		ErrorStage:         entry.ErrorStage,
		InboundDecodeMs:    entry.InboundDecodeMs,
		OutboundEncodeMs:   entry.OutboundEncodeMs,
		UpstreamDispatchMs: entry.UpstreamDispatchMs,
		UpstreamDecodeMs:   entry.UpstreamDecodeMs,
		ClientEncodeMs:     entry.ClientEncodeMs,
		FallbackChain:      datatypes.NewJSONSlice(entry.FallbackChain),
		RateLimitDecision:  entry.RateLimitDecision,
		RateLimitWaitMs:    entry.RateLimitWaitMs,
		RateLimitReason:    entry.RateLimitReason,
		RateLimitHits:      datatypes.NewJSONSlice(entry.RateLimitHits),
	}
	log.TraceRetentionStatus = entry.TraceRetentionStatus

	// 2. 结算提交后才通知来源 Agent 并交付日志。
	input := ChargeInput{RequestID: entry.RequestID, Log: &log, Usage: entry.BillingUsage(), Request: corebilling.Request{
		Kind: corebilling.RequestModel, StartedAt: time.Unix(entry.BillingStartedAt(), 0), UserID: entry.UserID,
		GroupID: entry.GroupID, TokenID: entry.TokenID, ChannelID: channelID, Pricing: pricing,
	}}
	if !s.coreFacts {
		input.writeLegacyLog = func(txCtx dao.Context, log *models.UsageLog) error {
			if err := txCtx.GetCoreDB().Create(log).Error; err != nil {
				return err
			}
			s.writeLegacyTraces(txCtx, log, entry)
			return nil
		}
	}
	charge, err := CommitCharge(daoCtx, input)
	if err != nil {
		return err
	}
	if charge.Inserted {
		if charge.UserMissing {
			s.Logger.Warn("计费用户已删除", zap.Uint("user_id", entry.UserID), zap.String("request_id", entry.RequestID))
		}
		if pricing.BYOK {
			metrics.BYOKRequestTotal.WithLabelValues(entry.OwnerType, entry.ModelName).Inc()
		}
		if err := PublishChargeUsages(ctx, s.Bus, agentID, charge); err != nil {
			s.Logger.Warn("回送已提交用量失败", zap.Error(err))
		}
		if s.coreFacts {
			log.FundingSourceID = charge.Settlement.FundingSourceID
			log.FundingSourceName = charge.FundingSourceName
			log.PlanID = charge.PlanID
			s.enqueueRequestLog(log, entry)
		} else {
			s.submitLegacyRollups(&log)
		}
	}
	if s.AutoDisabler != nil && len(entry.AutoDisableTriggers) > 0 {
		if err := s.AutoDisabler.DisableFromTriggers(ctx, entry.AutoDisableTriggers); err != nil {
			return fmt.Errorf("auto-disable channels: %w", err)
		}
	}
	return nil
}

func (s *Settler) enqueueRequestLog(log models.UsageLog, entry protocol.UsageLogEntry) {
	batch, err := buildLogBatch(log, entry)
	if err != nil {
		s.Logger.Warn("build request log batch failed", zap.String("request_id", entry.RequestID), zap.Error(err))
		return
	}
	result := s.LogQueue.Enqueue(batch)
	if !result.Accepted {
		s.Logger.Warn("request log delivery not accepted",
			zap.String("request_id", entry.RequestID),
			zap.Bool("dropped", result.Dropped), zap.String("reason", result.Error))
	}
}

func (s *Settler) writeLegacyTraces(txCtx dao.Context, log *models.UsageLog, entry protocol.UsageLogEntry) {
	traces, err := requestTraces(entry)
	if err != nil {
		s.Logger.Warn("decode legacy trace failed", zap.String("request_id", entry.RequestID), zap.Error(err))
		return
	}
	wrote := false
	for _, source := range traces {
		trace := models.UsageLogTrace(source)
		trace.ID = 0
		if err := txCtx.GetCoreDB().Create(&trace).Error; err != nil {
			s.Logger.Warn("write legacy request trace failed", zap.String("request_id", entry.RequestID), zap.Error(err))
			continue
		}
		wrote = true
	}
	if wrote {
		log.HasTrace = true
		if err := txCtx.GetCoreDB().Model(log).Update("has_trace", true).Error; err != nil {
			s.Logger.Warn("mark legacy request trace failed", zap.String("request_id", entry.RequestID), zap.Error(err))
		}
	}
}

func (s *Settler) submitLegacyRollups(log *models.UsageLog) {
	mutation := dao.NewAdminMutation(dao.NewContext(s.App)).Billing()
	writes := []struct {
		name string
		run  func() error
	}{
		{name: "usage_hourly", run: func() error { return mutation.UpsertHourlyBucket(log) }},
		{name: "duration_histogram", run: func() error { return mutation.UpsertDurationHistogram(log) }},
		{name: "ttft_histogram", run: func() error { return mutation.UpsertTTFTHistogram(log) }},
		{name: "tps_histogram", run: func() error { return mutation.UpsertTPSHistogram(log) }},
	}
	for _, write := range writes {
		if err := write.run(); err != nil {
			s.Logger.Warn("legacy usage aggregation failed", zap.String("projection", write.name), zap.Error(err))
		}
	}
}

type channelSnapshot struct {
	ChannelName string `json:"channel_name"`
	ChannelType int    `json:"channel_type"`
}

func parseChannelSnapshot(other string) (string, int) {
	if strings.TrimSpace(other) == "" {
		return "", 0
	}

	var snapshot channelSnapshot
	if err := json.Unmarshal([]byte(other), &snapshot); err != nil {
		return "", 0
	}
	return snapshot.ChannelName, snapshot.ChannelType
}
