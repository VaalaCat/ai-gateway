// internal/agent/reporter/uploader.go
package reporter

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/consts"
	"github.com/VaalaCat/ai-gateway/internal/pkg/deliveryqueue"
	"github.com/VaalaCat/ai-gateway/internal/pkg/netaddr"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/sourcegraph/conc/pool"
	"go.uber.org/zap"
)

const (
	uploadBackoffBase         = time.Second
	uploadBatchByteBudget     = 4 << 20
	usageProgressInterval     = 10 * time.Second
	retryIsolateAfterAttempts = 2
	unsupportedAPIUsageDelay  = 5 * time.Second
)

type GenericAPIUsageMetrics interface {
	AddUsageDropped(uint64)
	AddTraceSlimmed(uint64)
}

type UploaderConfig struct {
	Stream                   *UsageStream
	MasterURL                string
	AgentID                  string
	Secret                   string
	FlushInterval            time.Duration
	BatchMax                 int
	BackoffMaxSec            func() int
	Concurrency              func() int
	SlimBodyAfterAttempts    func() int
	StripTraceAfterAttempts  func() int
	BillingOnlyAfterAttempts func() int
	SupportsGenericAPIUsage  func() bool
	Metrics                  GenericAPIUsageMetrics
	Logger                   *zap.Logger
}

// UsageUploader 拉取本地文件流中的用量，按 HTTP 回执确认或退回。
type UsageUploader struct {
	cfg              UploaderConfig
	client           *http.Client
	url              string
	concurrency      func() int
	backoffMaxSec    func() int
	slimBodyAfter    func() int
	stripTraceAfter  func() int
	billingOnlyAfter func() int
	progressInterval time.Duration

	lastSuccessAt atomic.Int64
	lastErr       atomic.Value // string
}

// NewUsageUploader 创建共用文件流的 HTTP 用量上传器。
func NewUsageUploader(cfg UploaderConfig) (*UsageUploader, error) {
	// 1. 建立 HTTP 客户端；每个上传请求设置自己的超时。
	client, target, err := netaddr.MasterHTTPTarget(cfg.MasterURL, "/api/agents/usage")
	if err != nil {
		return nil, fmt.Errorf("resolve usage upload target: %w", err)
	}
	client.Timeout = 0

	// 2. 绑定文件流和可热更新的上传设置。
	return &UsageUploader{
		cfg:              cfg,
		client:           client,
		url:              target,
		concurrency:      intFnOr(cfg.Concurrency, 2),
		backoffMaxSec:    intFnOr(cfg.BackoffMaxSec, 60),
		slimBodyAfter:    intFnOr(cfg.SlimBodyAfterAttempts, 3),
		stripTraceAfter:  intFnOr(cfg.StripTraceAfterAttempts, 6),
		billingOnlyAfter: intFnOr(cfg.BillingOnlyAfterAttempts, 9),
		progressInterval: usageProgressInterval,
	}, nil
}

// Run 连续拉取并上传用量，处理完一批后再取下一批。
func (u *UsageUploader) Run(pullCtx, uploadCtx context.Context) {
	if u.cfg.Stream == nil {
		return
	}
	for pullCtx.Err() == nil {
		// 1. 短轮询本地流；即便拉取尾部出错，也处理已经收到的条目。
		deliveries, err := u.cfg.Stream.Fetch(pullCtx)
		if len(deliveries) > 0 {
			u.uploadDeliveries(uploadCtx, deliveries)
		}
		if err != nil && pullCtx.Err() == nil {
			u.lastErr.Store(err.Error())
			u.cfg.Logger.Warn("fetch usage failed", zap.Error(err))
			select {
			case <-pullCtx.Done():
			case <-time.After(max(time.Second, u.cfg.FlushInterval)):
			}
		}
	}
}

// drainCopy 打开副本，逐批上传到流为空或接管被取消，最后关闭副本。
func (u *UsageUploader) drainCopy(ctx context.Context, dir string) error {
	// 1. 副本使用独立的文件流和上传器。
	cfg := u.cfg
	stream, err := OpenUsageStream(dir, cfg.Logger)
	if err != nil {
		return err
	}
	defer stream.Close()
	cfg.Stream = stream
	uploader, err := NewUsageUploader(cfg)
	if err != nil {
		return err
	}
	if uploader.client.Transport != nil {
		defer uploader.CloseIdleConnections()
	}

	// 2. 等待未确认用量重投，裁剪只作用于本次上传。
	for ctx.Err() == nil {
		pending, err := stream.PendingCount(ctx)
		if err != nil || pending == 0 {
			return err
		}
		deliveries, err := stream.Fetch(ctx)
		if err != nil {
			return err
		}
		if len(deliveries) == 0 {
			continue
		}
		for i := range deliveries {
			deliveries[i].replaceDegraded = nil
		}
		uploader.uploadDeliveries(ctx, deliveries)
	}
	return ctx.Err()
}

// uploadDeliveries 续期本批用量，分组上传并逐条确认或退回。
func (u *UsageUploader) uploadDeliveries(ctx context.Context, deliveries []UsageDelivery) {
	// 1. 续期本批所有未结算的投递，包括正在等并发位置的条目。
	progressCtx, stopProgress := context.WithCancel(ctx)
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		ticker := time.NewTicker(u.progressInterval)
		defer ticker.Stop()
		for {
			select {
			case <-progressCtx.Done():
				return
			case <-ticker.C:
				for _, delivery := range deliveries {
					if err := delivery.InProgress(); err != nil {
						u.cfg.Logger.Warn("renew usage delivery failed", zap.Uint64("sequence", delivery.Sequence), zap.Error(err))
					}
				}
			}
		}
	}()
	defer func() {
		stopProgress()
		<-progressDone
	}()

	// 2. 退回旧 master 无法接收的 API 用量；其余按失败次数裁剪，重复失败的单条发送。
	type uploadBatch struct {
		deliveries []UsageDelivery
		entries    []protocol.ReportedUsage
	}
	var batches []uploadBatch
	var batch uploadBatch
	batchMax := max(1, u.cfg.BatchMax)
	supportsAPI := u.cfg.SupportsGenericAPIUsage != nil && u.cfg.SupportsGenericAPIUsage()
	for _, delivery := range deliveries {
		if ctx.Err() != nil || (delivery.Usage.IsAPI() && !supportsAPI) {
			delay := unsupportedAPIUsageDelay
			if ctx.Err() != nil {
				delay = 0
			}
			if err := delivery.postponeUpload(delay); err != nil {
				u.cfg.Logger.Warn("defer usage delivery failed", zap.Uint64("sequence", delivery.Sequence), zap.Error(err))
			}
			continue
		}
		failedAttempts := delivery.Attempts - 1
		level := delivery.DegradeLevel
		switch {
		case failedAttempts >= u.billingOnlyAfter():
			level = max(level, DegradeBillingOnly)
		case failedAttempts >= u.stripTraceAfter():
			level = max(level, DegradeStripTrace)
		}
		if level == DegradeNone && failedAttempts >= u.slimBodyAfter() && delivery.Bytes > slimThresholdBytes {
			delivery.Usage = slimOversizedReportedUsage([]protocol.ReportedUsage{delivery.Usage}, u.cfg.Logger)[0]
			u.cfg.Stream.countUsageSlimmed(delivery.Usage.IsAPI())
		}
		if level > delivery.DegradeLevel {
			applyUsageDegrade(&delivery.Usage, level)
			if delivery.replaceDegraded != nil {
				persisted, err := delivery.replaceDegraded(ctx, delivery.Usage, level)
				if err != nil {
					u.cfg.Logger.Warn("persist degraded usage failed", zap.Uint64("sequence", delivery.Sequence), zap.Error(err))
				}
				if persisted {
					continue
				}
			}
		}
		if failedAttempts >= retryIsolateAfterAttempts {
			batches = append(batches, uploadBatch{
				deliveries: []UsageDelivery{delivery},
				entries:    []protocol.ReportedUsage{delivery.Usage},
			})
			continue
		}

		// 3. 将其余用量按条数和 HTTP JSON 大小拆成子批。
		entries := append(batch.entries, delivery.Usage)
		if len(batch.entries) > 0 && (len(entries) > batchMax || usageReportSize(u.cfg.AgentID, entries) > uploadBatchByteBudget) {
			batches = append(batches, batch)
			batch = uploadBatch{}
			entries = append(batch.entries, delivery.Usage)
		}
		batch.entries = entries
		batch.deliveries = append(batch.deliveries, delivery)
	}
	if len(batch.entries) > 0 {
		batches = append(batches, batch)
	}

	// 4. 并发上传子批，仅在数量回执正确后确认。失败的序号各自退避。
	p := pool.New().WithMaxGoroutines(max(1, u.concurrency()))
	for _, batch := range batches {
		p.Go(func() {
			err := u.uploadOnce(ctx, batch.entries)
			if err == nil {
				u.lastSuccessAt.Store(time.Now().Unix())
			} else if ctx.Err() == nil {
				u.lastErr.Store(err.Error())
				u.cfg.Logger.Warn("usage upload failed, backing off", zap.Int("batch_size", len(batch.entries)), zap.Error(err))
			}
			for _, delivery := range batch.deliveries {
				var settleErr error
				if err == nil {
					settleErr = delivery.Ack()
				} else if ctx.Err() != nil {
					settleErr = delivery.postponeUpload(0)
				} else {
					settleErr = delivery.Nak(u.retryBackoff(delivery.Attempts))
				}
				if settleErr != nil {
					u.cfg.Logger.Warn("settle usage delivery failed", zap.Uint64("sequence", delivery.Sequence), zap.Error(settleErr))
				}
			}
		})
	}
	p.Wait()
}

// CloseIdleConnections 关闭上传器保留的空闲 HTTP 连接。
func (u *UsageUploader) CloseIdleConnections() {
	// 1. 释放 HTTP 客户端的空闲连接。
	u.client.CloseIdleConnections()
}

// LastSuccessAt 返回上一次投递成功的 Unix 秒时间戳。
func (u *UsageUploader) LastSuccessAt() int64 { return u.lastSuccessAt.Load() }

// LastError 返回最近一次上传失败的错误文本。
func (u *UsageUploader) LastError() string {
	if v, ok := u.lastErr.Load().(string); ok {
		return v
	}
	return ""
}

// retryBackoff 按一条用量的失败次数计算指数退避。
func (u *UsageUploader) retryBackoff(attempts int) time.Duration {
	// 1. 首次失败等 2 秒，随后倍增到热更新的上限。
	limit := time.Duration(u.backoffMaxSec()) * time.Second
	if limit <= 0 {
		return 0
	}
	return deliveryqueue.Backoff("agent-usage", attempts+1, uploadBackoffBase, limit, 0)
}

func intFnOr(fn func() int, def int) func() int {
	if fn == nil {
		return func() int { return def }
	}
	return fn
}

func usageReportSize(agentID string, batch []protocol.ReportedUsage) int {
	report, err := usageReport(agentID, batch)
	if err != nil {
		return int(^uint(0) >> 1)
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		return int(^uint(0) >> 1)
	}
	return len(encoded)
}

// uploadOnce marshals batch and posts it gzip-compressed (the measured ~12KB/s agent
// uplink makes compression a large win). Old masters that don't yet decompress gzip
// reject it with 400/415 (see postReport's Content-Encoding handling on the receiving
// end — a deployment-order concern, not a data problem); in that case the exact same
// plaintext bytes are resent uncompressed exactly once. A plaintext retry that also
// fails non-2xx is a genuinely bad request, not a stale master, so it is not retried
// again here — the caller's normal batch-level retry/degrade path takes over.
func (u *UsageUploader) uploadOnce(ctx context.Context, batch []protocol.ReportedUsage) error {
	report, err := usageReport(u.cfg.AgentID, batch)
	if err != nil {
		return err
	}
	plain, err := json.Marshal(report)
	if err != nil {
		return err
	}
	status, response, err := u.postReport(ctx, plain, true)
	if err == nil && (status == http.StatusBadRequest || status == http.StatusUnsupportedMediaType) {
		u.cfg.Logger.Warn("gzip upload rejected, falling back to plaintext once", zap.Int("status", status))
		status, response, err = u.postReport(ctx, plain, false)
	}
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("usage ingest returned %d", status)
	}
	return validateUsageAcceptance(response, len(report.Logs), len(report.APIRequests))
}

// postReport sends plain once, optionally gzip-compressed, and returns the HTTP status
// code; network-level errors (no response at all) are returned as err instead. The
// per-request timeout (uploadTimeoutFor) is sized off the actual bytes going out on the
// wire — compressed when useGzip succeeds — so gzip'd uploads aren't saddled with a
// timeout budget computed for the much larger uncompressed body.
func (u *UsageUploader) postReport(ctx context.Context, plain []byte, useGzip bool) (int, []byte, error) {
	body := plain
	encoding := ""
	if useGzip {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		if _, err := zw.Write(plain); err == nil && zw.Close() == nil {
			body = buf.Bytes()
			encoding = "gzip"
		} // 压缩失败极罕见:静默退回明文发送
	}
	// 按本次请求体积算超时(见 uploadTimeoutFor):子 context 只会让上限更短,不会更长——
	// 外层上传上下文仍然管着总的上限。
	ctx, cancel := context.WithTimeout(ctx, uploadTimeoutFor(len(body)))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	req.Header.Set(consts.HeaderXAgentID, u.cfg.AgentID)
	req.Header.Set(consts.HeaderXAgentSecret, u.cfg.Secret)
	resp, err := u.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	// 读干净 body 才能让底层连接被 keep-alive 复用,否则每次都新建连接。
	response, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, response, nil
}

func usageReport(agentID string, batch []protocol.ReportedUsage) (protocol.UsageReport, error) {
	report := protocol.UsageReport{AgentID: agentID}
	for _, item := range batch {
		if !item.Valid() {
			return protocol.UsageReport{}, fmt.Errorf("invalid reported usage item")
		}
		if item.LLM != nil {
			report.Logs = append(report.Logs, *item.LLM)
		} else {
			report.APIRequests = append(report.APIRequests, *item.API)
		}
	}
	return report, nil
}

func validateUsageAcceptance(response []byte, wantLogs, wantAPI int) error {
	var accepted struct {
		Accepted            *int `json:"accepted"`
		AcceptedLogs        *int `json:"accepted_logs"`
		AcceptedAPIRequests *int `json:"accepted_api_requests"`
	}
	if len(response) == 0 || json.Unmarshal(response, &accepted) != nil {
		return fmt.Errorf("usage ingest returned invalid acceptance body")
	}
	if accepted.AcceptedLogs != nil && accepted.AcceptedAPIRequests != nil {
		if *accepted.AcceptedLogs == wantLogs && *accepted.AcceptedAPIRequests == wantAPI {
			return nil
		}
		return fmt.Errorf("usage ingest acceptance mismatch: logs=%d/%d api=%d/%d",
			*accepted.AcceptedLogs, wantLogs, *accepted.AcceptedAPIRequests, wantAPI)
	}
	if wantAPI == 0 && accepted.Accepted != nil && *accepted.Accepted == wantLogs {
		return nil
	}
	return fmt.Errorf("usage ingest response omitted required acceptance counts")
}
