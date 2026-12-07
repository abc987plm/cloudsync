// 云端路径归一（P1）的契约测试：Windows 反斜杠不得进入云端路径，本地路径不得被改写。
package sync

import (
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestNormalizeCloudPath 纯函数表：只动云端分隔符，不吞空段以外的语义。
func TestNormalizeCloudPath(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"空串", "", ""},
		{"已是斜杠", "a/b/c.pdf", "a/b/c.pdf"},
		{"反斜杠", `WorkFlow\Work\项目\x.pdf`, "WorkFlow/Work/项目/x.pdf"},
		{"混合分隔符", `WorkFlow\Work/项目\x.pdf`, "WorkFlow/Work/项目/x.pdf"},
		{"重复斜杠", "a//b///c", "a/b/c"},
		{"反斜杠与重复斜杠", `a\\b//c`, "a/b/c"},
		{"保留前导斜杠", `/189/ecloud-test/x.pdf`, "/189/ecloud-test/x.pdf"},
		{"单段反斜杠", `a\b`, "a/b"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := normalizeCloudPath(c.in); got != c.want {
				t.Fatalf("normalizeCloudPath(%q) = %q, 期望 %q", c.in, got, c.want)
			}
		})
	}
}

// TestJoinCloudPathNormalizes 验证唯一入口 joinCloudPath 已在两端归一。
//
// 锁场景：同步根的云前缀被写成 Windows 形态（线上 58d18f0d 批的
// "WorkFlow\Work\…"）→ 拼出的 dst 仍必须是纯 "/" 云端路径。
func TestJoinCloudPathNormalizes(t *testing.T) {
	cases := []struct {
		name        string
		prefix, rel string
		want        string
	}{
		{"空前缀", "", `Work\a.pdf`, "Work/a.pdf"},
		{"根前缀", "/", `Work\a.pdf`, "Work/a.pdf"},
		{"反斜杠前缀", `WorkFlow\Work\项目`, "a.pdf", "WorkFlow/Work/项目/a.pdf"},
		{"反斜杠相对路径", "WorkFlow", `Work\项目\a.pdf`, "WorkFlow/Work/项目/a.pdf"},
		{"两端都是反斜杠", `WorkFlow\Work`, `项目\a.pdf`, "WorkFlow/Work/项目/a.pdf"},
		{"前缀带尾部斜杠", "docs/", "a.pdf", "docs/a.pdf"},
		{"相对路径为空", `WorkFlow\Work`, "", "WorkFlow/Work"},
		{"本地中文名", "docs", "佛山市12345热线/询价通知书（2026120101）.pdf",
			"docs/佛山市12345热线/询价通知书（2026120101）.pdf"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := joinCloudPath(c.prefix, c.rel)
			if got != c.want {
				t.Fatalf("joinCloudPath(%q, %q) = %q, 期望 %q", c.prefix, c.rel, got, c.want)
			}
			if strings.Contains(got, `\`) {
				t.Fatalf("云端路径不得含反斜杠: %q", got)
			}
			if strings.Contains(got, "//") {
				t.Fatalf("云端路径不得含重复分隔符: %q", got)
			}
		})
	}
}

// TestNewSyncTaskCloudPathOnlyUpload 构造层兜底：只洗云端路径，本地路径保持原生分隔符。
func TestNewSyncTaskCloudPathOnlyUpload(t *testing.T) {
	root := &model.SyncRoot{ID: "r1", AccountID: "acc1", LocalPath: `D:\媒体\同步`}
	localSrc := `D:\媒体\同步\Work\a.pdf`

	task := NewSyncTask(model.TransferUpload, root, `Work\a.pdf`,
		`WorkFlow\Work\a.pdf`, nil, localSrc, `WorkFlow\Work\a.pdf`, 506886)

	if task.DstPath != "WorkFlow/Work/a.pdf" {
		t.Fatalf("upload 的 dst（云端）应归一为斜杠: %q", task.DstPath)
	}
	if task.SrcPath != localSrc {
		t.Fatalf("本地 src 不得被改写: %q（期望 %q）", task.SrcPath, localSrc)
	}
	if !strings.Contains(task.SrcPath, `\`) {
		t.Fatalf("本地路径必须保留 Windows 反斜杠: %q", task.SrcPath)
	}
}

// TestNewSyncTaskKeepsLocalDstOnDownload 下载方向的 dst 是**本地**路径：
// 归一化绝不能碰它，否则 Windows 上会退化成 "/" 分隔的伪路径。
func TestNewSyncTaskKeepsLocalDstOnDownload(t *testing.T) {
	root := &model.SyncRoot{ID: "r1", AccountID: "acc1", LocalPath: `D:\媒体\同步`}
	localDst := `D:\媒体\同步\Work\a.pdf`
	cloudSrc := `WorkFlow\Work\a.pdf`

	task := NewSyncTask(model.TransferDownload, root, `Work\a.pdf`,
		cloudSrc, nil, `WorkFlow\Work\a.pdf`, localDst, 506886)

	if task.DstPath != localDst {
		t.Fatalf("download 的 dst（本地）不得被归一: %q（期望 %q）", task.DstPath, localDst)
	}
	if task.SrcPath != "WorkFlow/Work/a.pdf" {
		t.Fatalf("download 的 src（云端）应归一: %q", task.SrcPath)
	}
}
