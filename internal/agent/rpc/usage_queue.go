package rpc

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/VaalaCat/ai-gateway/internal/agent/reporter"
)

type UsageQueueOpParams struct {
	Op         string   `json:"op"`
	QueueIDs   []string `json:"queue_ids"`
	RequestIDs []string `json:"request_ids,omitempty"`
	Level      int      `json:"level,omitempty"`
}

type UsageQueueOpResult struct {
	Affected int `json:"affected"`
}

// HandleUsageQueue 读取用量投递看板数据。
func HandleUsageQueue(ctx context.Context, rep *reporter.Reporter) (any, error) {
	// 1. 读取当前用量流的汇总与重试明细。
	if rep == nil {
		return nil, fmt.Errorf("reporter not ready")
	}
	return rep.QueueSnapshot(ctx)
}

// HandleUsageQueueOp 解析看板参数并执行用量操作。
func HandleUsageQueueOp(ctx context.Context, rep *reporter.Reporter, params json.RawMessage) (any, error) {
	// 1. 解析操作和目标 ID。
	if rep == nil {
		return nil, fmt.Errorf("reporter not ready")
	}
	var p UsageQueueOpParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, fmt.Errorf("invalid params: %w", err)
	}

	// 2. 执行文件流操作并返回受影响的条数。
	n, err := rep.QueueOp(ctx, p.Op, reporter.QueueOpTargets{QueueIDs: p.QueueIDs, RequestIDs: p.RequestIDs}, p.Level)
	if err != nil {
		return nil, err
	}
	return UsageQueueOpResult{Affected: n}, nil
}
