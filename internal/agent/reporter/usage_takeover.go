package reporter

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"
)

// RunUsageTakeover 启动时扫描其他实例的积压，随后定期扫描，直到 agent 停止。
func (r *Reporter) RunUsageTakeover(ctx context.Context, ownDir string, wait time.Duration) {
	// 1. 串行执行每轮扫描。
	ticker := time.NewTicker(wait)
	defer ticker.Stop()
	for {
		r.scanUsageDirectories(ctx, ownDir, wait)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// scanUsageDirectories 逐个处理其他实例的用量目录。
func (r *Reporter) scanUsageDirectories(ctx context.Context, ownDir string, wait time.Duration) {
	// 1. 列出共享目录中的实例。
	root := filepath.Dir(ownDir)
	entries, err := os.ReadDir(root)
	if err != nil {
		r.logger.Warn("scan usage directories failed", zap.String("path", root), zap.Error(err))
		return
	}

	// 2. 跳过本实例和副本，依次接管空闲目录。
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if !entry.IsDir() || entry.Name() == filepath.Base(ownDir) || strings.HasSuffix(entry.Name(), ".copy") {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		if err := r.uploader.takeOverUsage(ctx, dir, wait); err != nil && ctx.Err() == nil {
			r.logger.Warn("take over usage failed", zap.String("path", dir), zap.Error(err))
		}
	}
}

// takeOverUsage 抢占空闲实例的副本目录，复制并排空用量，再清理原目录和副本。
func (u *UsageUploader) takeOverUsage(ctx context.Context, dir string, wait time.Duration) error {
	// 1. 跳过仍在使用的副本，移除过期副本。
	copyDir := dir + ".copy"
	modified, err := usageModTime(copyDir)
	if err == nil {
		if time.Since(modified) <= wait {
			return nil
		}
		if err := os.RemoveAll(copyDir); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// 2. 原目录已空闲时，创建独占的副本目录。
	modified, err = usageModTime(dir)
	if err != nil || time.Since(modified) <= wait {
		return err
	}
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}

	// 3. 只复制 JetStream，在副本上排空积压。
	copyStart := time.Now()
	if err := os.CopyFS(filepath.Join(copyDir, "jetstream"), os.DirFS(filepath.Join(dir, "jetstream"))); err != nil {
		return err
	}
	if err := u.drainCopy(ctx, copyDir); err != nil {
		return err
	}

	// 4. 保留复制开始后又有写入的原目录，最后释放副本。
	modified, err = usageModTime(dir)
	if err != nil {
		return err
	}
	if !modified.After(copyStart) {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return os.RemoveAll(copyDir)
}

// usageModTime 查找目录内最近修改的文件，无文件时取目录自身的修改时间。
func usageModTime(dir string) (time.Time, error) {
	// 1. 遍历所有子目录，比较文件的修改时间。
	var latest time.Time
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(latest) {
			latest = info.ModTime()
		}
		return nil
	})
	if err != nil || !latest.IsZero() {
		return latest, err
	}

	// 2. 刚抢占的空副本使用创建目录时的时间。
	info, err := os.Stat(dir)
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}
