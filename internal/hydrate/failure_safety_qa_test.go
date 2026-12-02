// SPDX-License-Identifier: AGPL-3.0-or-later
// failure_safety_qa_test.go —— QA 独立取证：V4① 回源下载失败时 .part 被清、旧 .data 完好。
//
// 为什么需要这个用例：失败路径最容易出两种数据事故——把用户还能读的旧 .data 删掉，
// 或留下半个 .part 让下次打开读到截断内容。这里同时断言三件事：旧字节不变、
// .part 不存在、也没有 .bak 残留（说明 promotePart 根本没走到不可逆的那一步）。
package hydrate

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/model"
)

type qaBrokenDownloader struct{ calls int }

func (d *qaBrokenDownloader) Download(_ context.Context, _ model.CloudPath, _ io.Writer,
	_ driver.DownloadOptions) error {
	d.calls++
	return errors.New("qa: 云端连接中断")
}

func (d *qaBrokenDownloader) DownloadRange(_ context.Context, _ model.CloudPath,
	_, _ int64, _ []byte) (int, error) {
	d.calls++
	return 0, errors.New("qa: 云端连接中断")
}

// TestQA_FailedDownloadClearsPartAndKeepsOldData 断言失败只清临时文件，不毁既有缓存。
func TestQA_FailedDownloadClearsPartAndKeepsOldData(t *testing.T) {
	h := qaNewFlightHarness(t)
	broken := &qaBrokenDownloader{}
	h.mgr.Downloader = broken

	req := HydrateRequest{
		Path: "/cloud/qa/fail.bin", AccountID: "qa-flight-acc",
		CloudID: "qa-fail-cloud", Version: "v1", Size: 36, Critical: true,
		ProcessName: "explorer.exe",
	}
	key := model.CacheKey(req.AccountID, req.CloudID, req.Version)
	dataPath := h.cm.Layout().DataPath(key)
	partPath := h.cm.Layout().PartPath(key)
	if err := os.MkdirAll(filepath.Dir(dataPath), 0o750); err != nil {
		t.Fatalf("建缓存目录失败: %v", err)
	}
	const oldContent = "old-valid-content-must-survive"
	if err := os.WriteFile(dataPath, []byte(oldContent), 0o600); err != nil {
		t.Fatalf("写旧 .data 失败: %v", err)
	}
	// 旧条目刻意设成 uncached 且 BytesOnDisk=0，避免被识别成缓存命中而跳过回源。
	now := time.Now().UnixMilli()
	if err := h.db.CacheEntries().Upsert(context.Background(), &model.CacheEntry{
		KeyHash: key, AccountID: req.AccountID, CloudID: req.CloudID, Version: req.Version,
		Size: int64(len(oldContent)), State: model.CacheUncached, StorePath: dataPath,
		BlockSize: model.DefaultBlockSize, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("写旧缓存条目失败: %v", err)
	}

	task, err := h.mgr.Hydrate(context.Background(), req)
	if err != nil {
		t.Fatalf("Hydrate 同步返回错误: %v", err)
	}
	if wErr := task.Wait(context.Background()); wErr == nil {
		t.Fatal("下载失败的任务却报告成功")
	}
	if broken.calls != 1 {
		t.Fatalf("驱动 Download 调用次数 = %d，期望 1", broken.calls)
	}
	if snap := task.Snapshot(); snap.State != TaskFailed {
		t.Fatalf("任务状态 = %s，期望 failed", snap.State)
	}

	got, err := os.ReadFile(dataPath)
	if err != nil || string(got) != oldContent {
		t.Fatalf("旧 .data 被破坏: got=%q err=%v", got, err)
	}
	if _, statErr := os.Stat(partPath); !os.IsNotExist(statErr) {
		t.Fatalf("失败后 .part 仍存在: stat=%v", statErr)
	}
	if _, statErr := os.Stat(dataPath + ".bak"); !os.IsNotExist(statErr) {
		t.Fatalf("失败后留下 .bak 残留: stat=%v", statErr)
	}
	entry, err := h.db.CacheEntries().Get(context.Background(), key)
	if err != nil || entry.State != model.CacheUncached {
		t.Fatalf("失败后缓存状态被改动: entry=%+v err=%v", entry, err)
	}
}
