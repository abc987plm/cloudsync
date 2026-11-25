// SPDX-License-Identifier: AGPL-3.0-or-later
// synctransfer_test.go —— 同步任务虚拟路径补全（P0 十轮 Bug 1）。
package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// captureSubmitter 记录收到的任务（fake inner）。
type captureSubmitter struct {
	got *model.TransferTask
	err error
}

func (c *captureSubmitter) Submit(_ context.Context, t *model.TransferTask) error {
	c.got = t
	return c.err
}

func rootIDPtr() *string { s := "root-1"; return &s }

// TestSyncTransferUploadPrefix 上传：账号内相对 dst 补全为完整虚拟路径。
func TestSyncTransferUploadPrefix(t *testing.T) {
	inner := &captureSubmitter{}
	sub := &syncTransferSubmitter{
		inner: inner,
		resolve: func(context.Context, string) (string, string, error) {
			return "189", "我的189", nil
		},
	}
	task := &model.TransferTask{
		Kind:       model.TransferUpload,
		AccountID:  "acc-1",
		SyncRootID: rootIDPtr(),
		SrcPath:    `D:\Docs\readme.txt`,
		DstPath:    "我的文档/readme.txt",
	}
	if err := sub.Submit(context.Background(), task); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if inner.got.DstPath != "/189/我的189/我的文档/readme.txt" {
		t.Fatalf("上传 dst 未补全完整虚拟路径: %q", inner.got.DstPath)
	}
	if inner.got.SrcPath != `D:\Docs\readme.txt` {
		t.Fatalf("本地 src 不应改动: %q", inner.got.SrcPath)
	}
	// 补全结果必须能被 ParseCloudPath 接受（transport 的校验口径）。
	if _, err := model.ParseCloudPath(inner.got.DstPath); err != nil {
		t.Fatalf("补全后的路径未通过 CloudPath 校验: %v", err)
	}
}

// TestSyncTransferDownloadPrefix 下载：云端 src 补全，本地 dst 不动。
func TestSyncTransferDownloadPrefix(t *testing.T) {
	inner := &captureSubmitter{}
	sub := &syncTransferSubmitter{
		inner: inner,
		resolve: func(context.Context, string) (string, string, error) {
			return "189", "alias1", nil
		},
	}
	task := &model.TransferTask{
		Kind:       model.TransferDownload,
		AccountID:  "acc-1",
		SyncRootID: rootIDPtr(),
		SrcPath:    "/我的文档/a.txt", // 带前导 / 也要归一（不产生 //）
		DstPath:    `D:\Sync\a.txt`,
	}
	if err := sub.Submit(context.Background(), task); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if inner.got.SrcPath != "/189/alias1/我的文档/a.txt" {
		t.Fatalf("下载 src 未补全: %q", inner.got.SrcPath)
	}
	if strings.Contains(inner.got.SrcPath, "//") {
		t.Fatalf("出现双斜杠: %q", inner.got.SrcPath)
	}
	if inner.got.DstPath != `D:\Sync\a.txt` {
		t.Fatalf("本地 dst 不应改动: %q", inner.got.DstPath)
	}
}

// TestSyncTransferMkdirPrefix 建目录任务：dst 同样补全为完整虚拟路径
// （P0 十六轮）。缺这一步 mkdir 会被 ParseCloudPath 判"必须以 / 开头"，
// 本地新建目录永远同步失败。
func TestSyncTransferMkdirPrefix(t *testing.T) {
	inner := &captureSubmitter{}
	sub := &syncTransferSubmitter{
		inner: inner,
		resolve: func(context.Context, string) (string, string, error) {
			return "189", "ecloud-test", nil
		},
	}
	task := &model.TransferTask{
		Kind:       model.TransferMkdir,
		AccountID:  "acc-1",
		SyncRootID: rootIDPtr(),
		SrcPath:    `D:\Docs\经典阅读`,
		DstPath:    "Docs/经典阅读",
	}
	if err := sub.Submit(context.Background(), task); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if inner.got.DstPath != "/189/ecloud-test/Docs/经典阅读" {
		t.Fatalf("mkdir dst 未补全: %q", inner.got.DstPath)
	}
	if _, err := model.ParseCloudPath(inner.got.DstPath); err != nil {
		t.Fatalf("补全后的 mkdir 路径未通过 CloudPath 校验: %v", err)
	}
}

// TestSyncTransferManualTaskUntouched 手工任务（无 SyncRootID）不补前缀。
func TestSyncTransferManualTaskUntouched(t *testing.T) {
	inner := &captureSubmitter{}
	sub := &syncTransferSubmitter{
		inner: inner,
		resolve: func(context.Context, string) (string, string, error) {
			t.Fatal("手工任务不应解析账号")
			return "", "", nil
		},
	}
	task := &model.TransferTask{
		Kind:      model.TransferUpload,
		AccountID: "acc-1",
		SrcPath:   `D:\x.txt`,
		DstPath:   "/189/alias1/x.txt", // 已完整
	}
	if err := sub.Submit(context.Background(), task); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if inner.got.DstPath != "/189/alias1/x.txt" {
		t.Fatalf("手工任务被误改: %q", inner.got.DstPath)
	}
}

// TestSyncTransferResolveError 账号解析失败必须报错（不得提交坏路径）。
func TestSyncTransferResolveError(t *testing.T) {
	inner := &captureSubmitter{}
	sub := &syncTransferSubmitter{
		inner: inner,
		resolve: func(context.Context, string) (string, string, error) {
			return "", "", errors.New("account gone")
		},
	}
	task := &model.TransferTask{
		Kind: model.TransferUpload, AccountID: "acc-x", SyncRootID: rootIDPtr(),
		SrcPath: "d", DstPath: "rel.txt",
	}
	if err := sub.Submit(context.Background(), task); err == nil {
		t.Fatal("解析失败应报错")
	}
	if inner.got != nil {
		t.Fatal("失败时不得提交任务")
	}
}
