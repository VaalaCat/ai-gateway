// internal/agent/reporter/uploader_test.go
package reporter

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/pkg/apiattempt"
	"github.com/VaalaCat/ai-gateway/internal/pkg/attemptproxy"
	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func autoDisableTrigger() attemptproxy.ChannelAutoDisableTrigger {
	return attemptproxy.ChannelAutoDisableTrigger{
		Source: attemptproxy.SourcePrivate, ChannelID: 9, Revision: 4,
		Reason: attemptproxy.ChannelAutoDisableReasonConsecutiveErrors,
	}
}

func entry(id string) protocol.UsageLogEntry {
	return protocol.UsageLogEntry{RequestID: id}
}

func reportedLLM(entries ...protocol.UsageLogEntry) []protocol.ReportedUsage {
	out := make([]protocol.ReportedUsage, 0, len(entries))
	for i := range entries {
		item := entries[i]
		out = append(out, protocol.ReportedUsage{LLM: &item})
	}
	return out
}

func newTestUploader(t *testing.T, url string) *UsageUploader {
	t.Helper()
	return testUploader(t, UploaderConfig{MasterURL: url, Stream: openTestUsageStream(t, zap.NewNop())})
}

func testUploader(t *testing.T, cfg UploaderConfig) *UsageUploader {
	t.Helper()
	if cfg.AgentID == "" {
		cfg.AgentID = "agent-t"
	}
	cfg.Secret, cfg.Logger = "sec-t", zap.NewNop()
	u, err := NewUsageUploader(cfg)
	require.NoError(t, err)
	t.Cleanup(u.CloseIdleConnections)
	return u
}

func startTestUploader(t *testing.T, u *UsageUploader) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		u.Run(ctx, ctx)
	}()
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

func TestUsageUploaderCloseIdleConnectionsClosesRealSocket(t *testing.T) {
	idle := make(chan struct{})
	closed := make(chan struct{})
	var idleOnce, closedOnce sync.Once
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"accepted":1}`)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateIdle:
			idleOnce.Do(func() { close(idle) })
		case http.StateClosed:
			closedOnce.Do(func() { close(closed) })
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	u := newTestUploader(t, srv.URL)
	if err := u.uploadOnce(context.Background(), reportedLLM(entry("socket"))); err != nil {
		t.Fatalf("uploadOnce: %v", err)
	}
	<-idle
	u.CloseIdleConnections()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("uploader idle socket remained open")
	}
}

// decodeMaybeGzip reads r's body off the wire (returned as raw, still-compressed-if-gzip
// bytes — callers simulating a server-side wire body-size limit assert against this),
// transparently gunzip'ing it when Content-Encoding: gzip is set, and JSON-decodes the
// plaintext result into report.
//
// Uses t.Errorf (never Fatal/FailNow) throughout: this runs inside httptest handler
// goroutines, not the test's own goroutine, and calling Fatal there only Goexits the
// handler goroutine — it leaves the HTTP response half-written and the client hanging,
// which surfaces as a baffling waitFor timeout instead of the real decode error.
func decodeMaybeGzip(t *testing.T, r *http.Request, report *protocol.UsageReport) []byte {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read body: %v", err)
		return raw
	}
	plain := raw
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Errorf("gzip reader: %v", err)
			return raw
		}
		defer zr.Close()
		plain, err = io.ReadAll(zr)
		if err != nil {
			t.Errorf("gunzip: %v", err)
			return raw
		}
	}
	if err := json.Unmarshal(plain, report); err != nil {
		t.Errorf("unmarshal body: %v", err)
	}
	return raw
}

func writeAcceptedReport(w http.ResponseWriter, report protocol.UsageReport) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"accepted_logs":%d,"accepted_api_requests":%d}`, len(report.Logs), len(report.APIRequests))
}

func decodeAndAcceptReport(t *testing.T, w http.ResponseWriter, r *http.Request) protocol.UsageReport {
	var report protocol.UsageReport
	decodeMaybeGzip(t, r, &report)
	writeAcceptedReport(w, report)
	return report
}

// must always gzip its request body (Content-Encoding: gzip) instead of sending plain
// JSON — the measured ~12KB/s agent uplink makes compression a large win.
func TestUploadOnceSendsGzip(t *testing.T) {
	var gotEncoding string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEncoding = r.Header.Get("Content-Encoding")
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, `{"accepted":1}`)
	}))
	defer srv.Close()
	u := newTestUploader(t, srv.URL)
	err := u.uploadOnce(context.Background(), reportedLLM(entry("a")))
	if err != nil {
		t.Fatal(err)
	}
	if gotEncoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", gotEncoding)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gotBody))
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	plain, _ := io.ReadAll(zr)
	var report protocol.UsageReport
	if err := json.Unmarshal(plain, &report); err != nil || len(report.Logs) != 1 {
		t.Fatalf("decompressed body invalid: %v %s", err, plain)
	}
}

func TestUploadRetryPreservesAutoDisableTriggerBody(t *testing.T) {
	trigger := autoDisableTrigger()
	var bodies [][]attemptproxy.ChannelAutoDisableTrigger
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var report protocol.UsageReport
		decodeMaybeGzip(t, r, &report)
		require.Len(t, report.Logs, 1)
		bodies = append(bodies, report.Logs[0].AutoDisableTriggers)
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeAcceptedReport(w, report)
	}))
	t.Cleanup(server.Close)
	uploader := newTestUploader(t, server.URL)
	entry := protocol.UsageLogEntry{
		RequestID: "triggered", AutoDisableTriggers: []attemptproxy.ChannelAutoDisableTrigger{trigger},
	}

	require.Error(t, uploader.uploadOnce(t.Context(), reportedLLM(entry)))
	require.NoError(t, uploader.uploadOnce(t.Context(), reportedLLM(entry)))

	require.Equal(t, [][]attemptproxy.ChannelAutoDisableTrigger{{trigger}, {trigger}}, bodies)
}

// TestUploadOncePlaintextFallbackOn400 covers the deployment-order escape hatch: an
// old master that doesn't understand gzip yet rejects it with 400 — uploadOnce must
// resend the exact same payload uncompressed once, rather than treating it as a
// terminal failure.
func TestUploadOncePlaintextFallbackOn400(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enc := r.Header.Get("Content-Encoding")
		calls = append(calls, enc)
		if enc == "gzip" {
			w.WriteHeader(400) // 老 master 不识别 gzip
			return
		}
		_, _ = io.WriteString(w, `{"accepted":1}`)
	}))
	defer srv.Close()
	u := newTestUploader(t, srv.URL)
	if err := u.uploadOnce(context.Background(), reportedLLM(entry("a"))); err != nil {
		t.Fatalf("fallback should succeed: %v", err)
	}
	if len(calls) != 2 || calls[0] != "gzip" || calls[1] != "" {
		t.Fatalf("calls = %v, want [gzip, plain]", calls)
	}
}

// TestUploadOnceFallbackOnlyOnce is the boundary case: if the plaintext retry *also*
// fails, uploadOnce must not loop forever alternating encodings — it returns the error
// after exactly one fallback attempt (a genuinely bad request, not a stale master).
func TestUploadOnceFallbackOnlyOnce(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		w.WriteHeader(400) // 明文也 400:真的坏请求,不能循环
	}))
	defer srv.Close()
	u := newTestUploader(t, srv.URL)
	if err := u.uploadOnce(context.Background(), reportedLLM(entry("a"))); err == nil {
		t.Fatal("must return error when plaintext also fails")
	}
	if n != 2 {
		t.Fatalf("attempts = %d, want exactly 2 (gzip + plaintext)", n)
	}
}
func TestUploadOnceRequiresExactAcceptedCountsForMixedUsage(t *testing.T) {
	tests := []struct {
		name     string
		response string
		wantErr  bool
	}{
		{name: "exact dual count", response: `{"accepted_logs":1,"accepted_api_requests":1}`},
		{name: "mismatched API count", response: `{"accepted_logs":1,"accepted_api_requests":0}`, wantErr: true},
		{name: "legacy accepted only", response: `{"accepted":2}`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, test.response)
			}))
			t.Cleanup(server.Close)
			uploader := newTestUploader(t, server.URL)
			batch := []protocol.ReportedUsage{
				{LLM: &protocol.UsageLogEntry{RequestID: "shared"}},
				{API: &protocol.APIUsageEntry{RequestID: "shared"}},
			}

			err := uploader.uploadOnce(t.Context(), batch)
			require.Equal(t, test.wantErr, err != nil)
		})
	}
}

func TestUsageUploadRecovery(t *testing.T) {
	// 1. 同一地址最初拒绝连接，随后依次返回 502、错误回执和有效回执。
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	stream := openTestUsageStream(t, zap.NewNop())
	u := testUploader(t, UploaderConfig{
		Stream:        stream,
		MasterURL:     "http://" + addr,
		BatchMax:      4,
		BackoffMaxSec: func() int { return 1 },
	})
	require.NoError(t, stream.Publish(t.Context(), llmUsage("recover-me")))
	startTestUploader(t, u)
	require.Eventually(t, func() bool {
		return strings.Contains(u.LastError(), "connection refused")
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, usagePending(t, stream))

	var accepted atomic.Bool
	results := make(chan protocol.UsageReport, 4)
	var calls atomic.Int32
	listener, err = net.Listen("tcp", addr)
	require.NoError(t, err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var report protocol.UsageReport
		decodeMaybeGzip(t, req, &report)
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
		case 2:
			_, _ = io.WriteString(w, `{"accepted":0}`)
		default:
			if accepted.Load() {
				writeAcceptedReport(w, report)
				return
			}
			_, _ = io.WriteString(w, `{"accepted":0}`)
		}
		results <- report
	})}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })

	// 2. 两种拒收都保留原件；master 恢复后无需手动唤醒就送清。
	for _, wantErr := range []string{"502", "acceptance"} {
		select {
		case report := <-results:
			require.Len(t, report.Logs, 1)
			require.Equal(t, "recover-me", report.Logs[0].RequestID)
		case <-time.After(4 * time.Second):
			t.Fatal("usage was not retried")
		}
		require.Eventually(t, func() bool { return strings.Contains(u.LastError(), wantErr) }, time.Second, 10*time.Millisecond)
		require.Equal(t, 1, usagePending(t, stream))
	}
	accepted.Store(true)
	waitUsageStreamMsgs(t, stream, 0)
	require.NotZero(t, u.LastSuccessAt())
}

func TestUsageUploadSlowAck(t *testing.T) {
	for _, stopUploader := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%t", stopUploader), func(t *testing.T) {
			// 1. 一批有两个单条子批，并发度是 1，第一条占住 HTTP。
			entered := make(chan protocol.UsageReport, 2)
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var report protocol.UsageReport
				decodeMaybeGzip(t, req, &report)
				entered <- report
				select {
				case <-req.Context().Done():
				case <-release:
					writeAcceptedReport(w, report)
				}
			}))
			t.Cleanup(srv.Close)
			stream := openTestUsageStream(t, zap.NewNop())
			consumerCfg := stream.consumer.CachedInfo().Config
			consumerCfg.AckWait = 600 * time.Millisecond
			_, err := stream.stream.UpdateConsumer(t.Context(), consumerCfg)
			require.NoError(t, err)
			for _, id := range []string{"slow", "waiting"} {
				require.NoError(t, stream.Publish(t.Context(), llmUsage(id)))
			}
			u := testUploader(t, UploaderConfig{
				Stream:      stream,
				MasterURL:   srv.URL,
				BatchMax:    1,
				Concurrency: func() int { return 1 },
			})
			u.progressInterval = 50 * time.Millisecond
			stop := startTestUploader(t, u)
			select {
			case report := <-entered:
				require.Equal(t, "slow", report.Logs[0].RequestID)
			case <-time.After(2 * time.Second):
				t.Fatal("slow upload did not start")
			}

			// 2. 超过 AckWait 后，上传中和等待上传的条目都没有重投。
			time.Sleep(consumerCfg.AckWait + 100*time.Millisecond)
			batch, err := stream.consumer.FetchNoWait(4)
			require.NoError(t, err)
			for msg := range batch.Messages() {
				t.Errorf("unexpected redelivery while uploader is renewing: %s", msg.Data())
			}
			require.NoError(t, batch.Error())
			if !stopUploader {
				close(release)
				waitUsageStreamMsgs(t, stream, 0)
				return
			}

			// 3. 取消上传后，不再续期；两条用量都能重新取得。
			stop()
			redelivered, err := stream.Fetch(t.Context())
			require.NoError(t, err)
			require.Len(t, redelivered, 2)
			for _, delivery := range redelivered {
				require.EqualValues(t, 2, delivery.NumDelivered)
				require.NoError(t, delivery.Ack())
			}
			waitUsageStreamMsgs(t, stream, 0)
		})
	}
}

func TestOfflineAPIUsageDeferred(t *testing.T) {
	// 1. 模拟 Master 用量端点，第一次上传不返回 API 用量确认数。
	var supportsAPI atomic.Bool
	var attempts int
	reports := make(chan protocol.UsageReport, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var report protocol.UsageReport
		decodeMaybeGzip(t, r, &report)
		reports <- report
		attempts++
		if attempts == 1 {
			_, _ = io.WriteString(w, `{"accepted":1}`)
			return
		}
		writeAcceptedReport(w, report)
	}))
	t.Cleanup(srv.Close)
	stream := openTestUsageStream(t, zap.NewNop())
	u := testUploader(t, UploaderConfig{
		Stream:                  stream,
		MasterURL:               srv.URL,
		SupportsGenericAPIUsage: supportsAPI.Load,
	})
	ctx := t.Context()
	usage := apiUsage("offline-api")
	require.NoError(t, stream.Publish(ctx, usage))

	// 2. 无当前会话能力时不发送也不确认，连上后缺少 API 确认数也继续排队。
	for _, tc := range []struct {
		name     string
		supports bool
		pending  uint64
	}{
		{name: "disconnected", pending: 1},
		{name: "reconnected without API acknowledgement", supports: true, pending: 1},
		{name: "reconnected with API acknowledgement", supports: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			supportsAPI.Store(tc.supports)
			batch, err := stream.Fetch(ctx)
			require.NoError(t, err)
			require.Len(t, batch, 1)
			require.Equal(t, usage.QueueID(), batch[0].Usage.QueueID())
			u.uploadDeliveries(ctx, batch)
			if tc.supports {
				require.Len(t, reports, 1)
				report := <-reports
				require.Len(t, report.APIRequests, 1)
				require.Equal(t, "offline-api", report.APIRequests[0].RequestID)
			} else {
				require.Empty(t, reports)
			}
			waitUsageStreamMsgs(t, stream, tc.pending)
			if tc.pending > 0 {
				affected, err := stream.QueueOp(ctx, "retry_now", QueueOpTargets{QueueIDs: []string{usage.QueueID()}}, 0)
				require.NoError(t, err)
				require.Equal(t, 1, affected)
			}
		})
	}
}

func TestUploaderKeepsAPIQueuedForLegacyMasterWhileDeliveringLLM(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			var supports atomic.Bool
			results := make(chan protocol.UsageReport, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var report protocol.UsageReport
				decodeMaybeGzip(t, req, &report)
				if len(report.APIRequests) == 0 {
					_, _ = fmt.Fprintf(w, `{"accepted":%d}`, len(report.Logs))
				} else {
					writeAcceptedReport(w, report)
				}
				results <- report
			}))
			t.Cleanup(srv.Close)
			dir := t.TempDir()
			stream, err := OpenUsageStream(dir, zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(stream.Close)
			cfg := UploaderConfig{
				Stream:                   stream,
				MasterURL:                srv.URL,
				BatchMax:                 4,
				SupportsGenericAPIUsage:  supports.Load,
				StripTraceAfterAttempts:  func() int { return 2 },
				BillingOnlyAfterAttempts: func() int { return 3 },
			}
			u := testUploader(t, cfg)
			api := apiUsage("api-first")
			api.API.Trace = &apiattempt.APIExecutionTrace{
				RequestBody: &apiattempt.APIBodyCapture{Data: "keep request trace"},
			}
			ctx := t.Context()
			require.NoError(t, stream.Publish(ctx, api))
			require.NoError(t, stream.Publish(ctx, llmUsage("llm-second")))

			// 1. 旧 master 收到模型用量。看板加速 API 暂缓的几个周期，超过两个裁剪门槛。
			for attempt := 1; attempt <= 4; attempt++ {
				batch, err := stream.Fetch(ctx)
				require.NoError(t, err)
				require.NotEmpty(t, batch)
				require.Equal(t, api.QueueID(), batch[0].Usage.QueueID())
				require.EqualValues(t, attempt, batch[0].NumDelivered)
				u.uploadDeliveries(ctx, batch)
				affected, err := stream.QueueOp(ctx, "retry_now", QueueOpTargets{QueueIDs: []string{api.QueueID()}}, 0)
				require.NoError(t, err)
				require.Equal(t, 1, affected)
			}
			select {
			case report := <-results:
				require.Len(t, report.Logs, 1)
				require.Equal(t, "llm-second", report.Logs[0].RequestID)
				require.Empty(t, report.APIRequests)
			default:
				t.Fatal("legacy master did not receive model usage")
			}
			require.Empty(t, results)

			// 2. master 支持 API 后，首次真正上传仍带原 trace，包括 agent 重新打开文件流的情况。
			if restart {
				stream.Close()
				stream, err = OpenUsageStream(dir, zap.NewNop())
				require.NoError(t, err)
				t.Cleanup(stream.Close)
				cfg.Stream = stream
				u = testUploader(t, cfg)
			}
			supports.Store(true)
			startTestUploader(t, u)
			select {
			case report := <-results:
				require.Len(t, report.APIRequests, 1)
				require.Equal(t, "api-first", report.APIRequests[0].RequestID)
				require.Equal(t, api.API.Trace, report.APIRequests[0].Trace)
			case <-time.After(unsupportedAPIUsageDelay + 3*time.Second):
				t.Fatal("API did not retry after capability upgrade")
			}
			waitUsageStreamMsgs(t, stream, 0)
		})
	}
}

func TestUsageUploadContinuesPastPoisonAndDegradesRetry(t *testing.T) {
	// 1. 有毒用量与正常用量同批，master 只接受不含毒条目的子批。
	var poisonCalls atomic.Int32
	var goodCalls atomic.Int32
	var finalPoison protocol.UsageLogEntry
	final := make(chan protocol.UsageLogEntry, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var report protocol.UsageReport
		decodeMaybeGzip(t, req, &report)
		for _, usage := range report.Logs {
			if usage.RequestID == "poison" {
				poisonCalls.Add(1)
				if len(report.Logs) != 1 || usage.TraceData != "" {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				final <- usage
			} else {
				goodCalls.Add(1)
			}
		}
		writeAcceptedReport(w, report)
	}))
	t.Cleanup(srv.Close)
	stream := openTestUsageStream(t, zap.NewNop())
	u := testUploader(t, UploaderConfig{
		Stream:                  stream,
		MasterURL:               srv.URL,
		BatchMax:                4,
		BackoffMaxSec:           func() int { return 1 },
		StripTraceAfterAttempts: func() int { return 3 },
	})
	poison := llmUsage("poison")
	poison.LLM.TraceData, poison.LLM.PromptTokens = `{"body":"keep until retry"}`, 42
	poison.LLM.AutoDisableTriggers = []attemptproxy.ChannelAutoDisableTrigger{autoDisableTrigger()}
	require.NoError(t, stream.Publish(t.Context(), poison))
	require.NoError(t, stream.Publish(t.Context(), llmUsage("not-poison")))
	startTestUploader(t, u)

	// 2. 正常件独立送达；达到裁剪门槛后，毒条目仍带账单与停用触发信息。
	select {
	case finalPoison = <-final:
	case <-time.After(7 * time.Second):
		t.Fatal("poison was not isolated and degraded")
	}
	waitUsageStreamMsgs(t, stream, 0)
	require.EqualValues(t, 42, finalPoison.PromptTokens)
	require.Equal(t, poison.LLM.AutoDisableTriggers, finalPoison.AutoDisableTriggers)
	require.EqualValues(t, 4, poisonCalls.Load())
	require.GreaterOrEqual(t, goodCalls.Load(), int32(1))
}

func usagePending(t *testing.T, stream *UsageStream) int {
	t.Helper()
	n, err := stream.PendingCount(t.Context())
	require.NoError(t, err)
	return n
}

func TestUsageUploaderProcessesOneBatchWithConcurrentSubBatches(t *testing.T) {
	// 1. 前两次 HTTP 调用占住并发位置，观察 JetStream 是否继续取件。
	release := make(chan struct{})
	entered := make(chan protocol.UsageReport, 8)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var report protocol.UsageReport
		decodeMaybeGzip(t, req, &report)
		call := calls.Add(1)
		entered <- report
		if call <= 2 {
			select {
			case <-req.Context().Done():
			case <-release:
			}
		}
		writeAcceptedReport(w, report)
	}))
	t.Cleanup(srv.Close)
	stream := openTestUsageStream(t, zap.NewNop())
	u := testUploader(t, UploaderConfig{
		Stream:        stream,
		MasterURL:     srv.URL,
		FlushInterval: time.Hour,
		BatchMax:      2,
		Concurrency:   func() int { return 2 },
	})
	for i := range 11 {
		require.NoError(t, stream.Publish(t.Context(), llmUsage(fmt.Sprintf("usage-%d", i))))
	}
	startTestUploader(t, u)
	for range 2 {
		select {
		case report := <-entered:
			require.Len(t, report.Logs, 2)
		case <-time.After(2 * time.Second):
			t.Fatal("expected two concurrent sub-batches")
		}
	}
	snap, err := stream.QueueSnapshot(t.Context())
	require.NoError(t, err)
	require.Equal(t, 4, snap.Inflight)
	require.Equal(t, 7, snap.StoreLen)

	// 2. 子批一结束就顺着积压继续发，不等周期定时器。
	close(release)
	waitUsageStreamMsgs(t, stream, 0)
	require.EqualValues(t, 6, calls.Load())
}

func TestUsageUploaderSplitsByEncodedHTTPBudget(t *testing.T) {
	// 1. 四条消息分别贴住 1MiB，整体转换成 HTTP 用量报文后超出 4MiB。
	stream := openTestUsageStream(t, zap.NewNop())
	var entries []protocol.ReportedUsage
	for i := range usageFetchMaxItems {
		usage := llmUsage(fmt.Sprintf("large-%d", i))
		usage.LLM.TraceData = strings.Repeat("x", usageMaxMsgSize-entrySize(usage)-len(`,"trace_data":""`))
		entries = append(entries, usage)
		require.NoError(t, stream.Publish(t.Context(), usage))
	}
	waitUsageStreamMsgs(t, stream, uint64(len(entries)))
	agentID := strings.Repeat("a", 128)
	require.Greater(t, usageReportSize(agentID, entries), uploadBatchByteBudget)

	// 2. 各子批的真实 HTTP 正文都在预算内，全部条目最终由 master 接收。
	var uploaded atomic.Int32
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		report := decodeAndAcceptReport(t, w, req)
		plain, err := json.Marshal(report)
		if err != nil || len(plain) > uploadBatchByteBudget {
			t.Errorf("HTTP batch has %d JSON bytes: %v", len(plain), err)
		}
		uploaded.Add(int32(len(report.Logs)))
		calls.Add(1)
	}))
	t.Cleanup(srv.Close)
	u := testUploader(t, UploaderConfig{
		Stream:    stream,
		MasterURL: srv.URL,
		AgentID:   agentID,
		BatchMax:  usageFetchMaxItems,
	})
	startTestUploader(t, u)
	waitUsageStreamMsgs(t, stream, 0)
	require.EqualValues(t, len(entries), uploaded.Load())
	require.EqualValues(t, 2, calls.Load())
}

func TestDrainUsageCopy(t *testing.T) {
	for _, failFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail_first=%t", failFirst), func(t *testing.T) {
			// 1. 副本保留多批用量，本实例另有待上报用量。
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dir := t.TempDir()
			stream, err := OpenUsageStream(dir, zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(stream.Close)
			ids := []string{"a", "b", "c", "d", "e"}
			for _, id := range ids {
				require.NoError(t, stream.Publish(ctx, llmUsage(id)))
			}
			stream.Close()
			own := openTestUsageStream(t, zap.NewNop())
			require.NoError(t, own.Publish(ctx, llmUsage("own")))

			// 2. 模拟 master 短暂不可用，重投时触发裁剪。
			var calls atomic.Int32
			var mu sync.Mutex
			var received []string
			master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 && failFirst {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				report := decodeAndAcceptReport(t, w, r)
				mu.Lock()
				defer mu.Unlock()
				for _, log := range report.Logs {
					received = append(received, log.RequestID)
				}
			}))
			t.Cleanup(master.Close)
			uploader := testUploader(t, UploaderConfig{
				MasterURL:               master.URL,
				Stream:                  own,
				BatchMax:                4,
				BackoffMaxSec:           func() int { return 1 },
				StripTraceAfterAttempts: func() int { return 1 },
			})
			require.NoError(t, uploader.drainCopy(ctx, dir))

			// 3. 副本没有新增序号且全部确认，本实例仍能独立读取和确认。
			mu.Lock()
			defer mu.Unlock()
			require.ElementsMatch(t, ids, received)
			stream, err = OpenUsageStream(dir, zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(stream.Close)
			info, err := stream.stream.Info(ctx)
			require.NoError(t, err)
			require.Zero(t, info.State.Msgs)
			require.EqualValues(t, len(ids), info.State.LastSeq)
			batch, err := own.Fetch(ctx)
			require.NoError(t, err)
			require.Len(t, batch, 1)
			require.Equal(t, "own", batch[0].Usage.RequestID())
			require.NoError(t, batch[0].Ack())
		})
	}
}
