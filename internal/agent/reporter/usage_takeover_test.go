package reporter

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VaalaCat/ai-gateway/internal/pkg/protocol"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestUsageTakeover(t *testing.T) {
	for _, tt := range []struct {
		name             string
		fresh            bool
		copy             string
		writeDuringDrain bool
		unavailable      bool
		compete          bool
	}{
		{name: "idle"},
		{name: "recent write", fresh: true},
		{name: "fresh copy", copy: "fresh"},
		{name: "stale copy", copy: "stale"},
		{name: "master unavailable", unavailable: true},
		{name: "written after copy", writeDuringDrain: true},
		{name: "competing instances", compete: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// 1. 旧实例留下积压和请求体，部分场景还留有上次的副本。
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			root := t.TempDir()
			dir := filepath.Join(root, "old")
			copyDir := dir + ".copy"
			old, err := OpenUsageStream(dir, zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(old.Close)
			for _, id := range []string{"one", "two"} {
				require.NoError(t, old.Publish(ctx, llmUsage(id)))
			}
			old.Close()
			bodyDir := filepath.Join(dir, "request-bodies")
			require.NoError(t, os.Mkdir(bodyDir, 0o700))
			body := filepath.Join(bodyDir, "body")
			require.NoError(t, os.WriteFile(body, []byte("old"), 0o600))
			ageUsageDirectory(t, dir)
			if tt.fresh {
				require.NoError(t, os.WriteFile(body, []byte("recent"), 0o600))
			}
			if tt.copy != "" {
				require.NoError(t, os.Mkdir(copyDir, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(copyDir, "marker"), nil, 0o600))
				if tt.copy == "stale" {
					ageUsageDirectory(t, copyDir)
				}
			}

			// 2. 在 master 收到首批用量时模拟中断或旧实例重新写入。
			firstCtx, stopFirst := context.WithCancel(ctx)
			defer stopFirst()
			var calls atomic.Int32
			var mu sync.Mutex
			var received []string
			master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var report protocol.UsageReport
				decodeMaybeGzip(t, r, &report)
				if calls.Add(1) == 1 {
					if _, err := os.Stat(filepath.Join(copyDir, "request-bodies")); !os.IsNotExist(err) {
						t.Errorf("request bodies copied: %v", err)
					}
					if tt.unavailable {
						w.WriteHeader(http.StatusBadGateway)
						stopFirst()
						return
					}
					if tt.writeDuringDrain {
						if err := os.WriteFile(body, []byte("new"), 0o600); err != nil {
							t.Error(err)
						}
					}
				}
				mu.Lock()
				for _, log := range report.Logs {
					received = append(received, log.RequestID)
				}
				mu.Unlock()
				writeAcceptedReport(w, report)
			}))
			t.Cleanup(master.Close)

			// 3. 一个或两个实例同时扫描，只有抢到副本的一方上传。
			const wait = time.Minute
			var workers sync.WaitGroup
			var rep *Reporter
			var ownDir string
			instances := 1
			if tt.compete {
				instances = 2
			}
			start := make(chan struct{})
			for i := range instances {
				uploader := testUploader(t, UploaderConfig{
					MasterURL: master.URL,
					BatchMax:  4,
				})
				rep = New(nil, zap.NewNop(), nil, uploader)
				ownDir = filepath.Join(root, fmt.Sprintf("new-%d", i))
				require.NoError(t, os.Mkdir(ownDir, 0o700))
				worker, own := rep, ownDir
				workers.Go(func() {
					<-start
					worker.scanUsageDirectories(firstCtx, own, wait)
				})
			}
			close(start)
			workers.Wait()
			require.NoError(t, ctx.Err())
			require.DirExists(t, ownDir)
			if tt.fresh || tt.copy == "fresh" {
				require.Zero(t, calls.Load())
				require.DirExists(t, dir)
				if tt.copy == "fresh" {
					require.FileExists(t, filepath.Join(copyDir, "marker"))
				} else {
					require.NoDirExists(t, copyDir)
				}
				return
			}

			// 4. 中断或原目录有新写入时，等目录再次空闲后重试。
			want := []string{"one", "two"}
			if tt.unavailable || tt.writeDuringDrain {
				require.DirExists(t, dir)
				if tt.unavailable {
					require.DirExists(t, copyDir)
					ageUsageDirectory(t, copyDir)
				} else {
					require.NoDirExists(t, copyDir)
					want = append(want, "one", "two")
				}
				ageUsageDirectory(t, dir)
				rep.scanUsageDirectories(ctx, ownDir, wait)
			}
			require.NoDirExists(t, dir)
			require.NoDirExists(t, copyDir)
			mu.Lock()
			defer mu.Unlock()
			require.ElementsMatch(t, want, received)
		})
	}
}

// ageUsageDirectory 把目录中每个文件的修改时间设为一小时前。
func ageUsageDirectory(t *testing.T, dir string) {
	t.Helper()
	// 1. 只修改文件时间，目录本身仍是新建的。
	old := time.Now().Add(-time.Hour)
	require.NoError(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		return os.Chtimes(path, old, old)
	}))
}
