package apiusage

import (
	"context"
	"errors"
	"fmt"
	"time"

	corebilling "github.com/VaalaCat/ai-gateway/internal/billing"
	"github.com/VaalaCat/ai-gateway/internal/dao"
	"github.com/VaalaCat/ai-gateway/internal/master/billing"
	"github.com/VaalaCat/ai-gateway/internal/master/logqueue"
	"github.com/VaalaCat/ai-gateway/internal/models"
	"github.com/VaalaCat/ai-gateway/internal/pkg/app"
	"github.com/VaalaCat/ai-gateway/internal/pkg/deliveryqueue"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type APIServiceFinder interface {
	FindByID(context.Context, uint) (*models.APIService, error)
}

type APIRequestLogQueue interface {
	Enqueue(logqueue.LogBatch) deliveryqueue.EnqueueResult
}

type APISettlement struct {
	RequestID         string
	Quota             int64
	SourceAgentID     string
	FundingSourceID   uint
	FundingSourceName string
	PlanID            uint
}

type APIUsageSettler struct {
	services APIServiceFinder
	app      dao.AppProvider
	bus      app.EventBus
	logger   *zap.Logger
	logs     APIRequestLogQueue
}

func NewAPIUsageSettler(services APIServiceFinder) *APIUsageSettler {
	return &APIUsageSettler{services: services, logger: zap.NewNop()}
}

func NewMasterAPIUsageSettler(application dao.AppProvider, bus app.EventBus, logger *zap.Logger, logs APIRequestLogQueue) *APIUsageSettler {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &APIUsageSettler{services: apiServiceFinder{app: application}, app: application, bus: bus, logger: logger, logs: logs}
}

func (s *APIUsageSettler) Settle(ctx context.Context, entry protocol.APIUsageEntry) (APISettlement, error) {
	settlement := APISettlement{RequestID: entry.RequestID, SourceAgentID: entry.SourceAgentID}
	service, missing, err := s.findService(ctx, entry.APIServiceID)
	if err != nil {
		return settlement, err
	}
	usage := entry.BillingUsage()
	var price int64
	if service != nil {
		price = service.PricePerCall
	}
	if s.app == nil {
		if usage.Dispatched {
			settlement.Quota = price
		}
		return settlement, nil
	}
	charge, err := billing.CommitCharge(dao.NewContextWithContext(s.app, ctx), billing.ChargeInput{
		RequestID: entry.RequestID, Usage: usage, Request: corebilling.Request{
			Kind: corebilling.RequestAPI, StartedAt: time.Unix(entry.BillingStartedAt(), 0), UserID: entry.UserID,
			GroupID: entry.GroupID, TokenID: entry.TokenID, Pricing: corebilling.Pricing{PricePerCall: price},
		},
	})
	settlement.Quota = charge.Settlement.Costs.TotalCost
	if err != nil || !charge.Inserted {
		return settlement, err
	}
	settlement.FundingSourceID = charge.Settlement.FundingSourceID
	settlement.FundingSourceName = charge.FundingSourceName
	settlement.PlanID = charge.PlanID
	if charge.UserMissing {
		s.logger.Warn("计费用户已删除", zap.Uint("user_id", entry.UserID), zap.String("request_id", entry.RequestID))
	}
	if err := billing.PublishChargeUsages(ctx, s.bus, entry.SourceAgentID, charge); err != nil {
		s.logger.Warn("回送已提交用量失败", zap.Error(err))
	}
	s.enqueueLog(entry, settlement, service, missing)
	return settlement, nil
}

func (s *APIUsageSettler) findService(ctx context.Context, id uint) (*models.APIService, bool, error) {
	if s.services == nil {
		return nil, false, fmt.Errorf("api service finder is unavailable")
	}
	service, err := s.services.FindByID(ctx, id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, true, nil
	}
	return service, false, err
}

func (s *APIUsageSettler) enqueueLog(entry protocol.APIUsageEntry, settlement APISettlement, service *models.APIService, serviceMissing bool) {
	if s.logs == nil {
		return
	}
	batch, err := BuildLogBatch(entry, settlement, service)
	if err != nil {
		s.logger.Warn("build api request log batch failed", zap.String("request_id", entry.RequestID), zap.Error(err))
		return
	}
	batch.APIRequest.ServiceMissingAtSettlement = serviceMissing
	if result := s.logs.Enqueue(batch); !result.Accepted {
		s.logger.Warn("api request log delivery not accepted", zap.String("request_id", entry.RequestID), zap.Bool("dropped", result.Dropped), zap.String("reason", result.Error))
	}
}

type apiServiceFinder struct{ app dao.AppProvider }

func (f apiServiceFinder) FindByID(ctx context.Context, id uint) (*models.APIService, error) {
	return dao.NewAdminQuery(dao.NewContextWithContext(f.app, ctx)).APIService().GetByID(id)
}
