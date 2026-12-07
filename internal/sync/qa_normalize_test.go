// QA 独立复验 V4：云端路径归一的边界与误伤。
//
// 与 cloudpath_test.go 的差异：
//   - 幂等性 normalize(normalize(x)) == normalize(x)（工程师只测单次）；
//   - download + 云端前缀为空（根目录）组合（工程师只测了 upload 与 download 各一条）；
//   - mkdir 方向；
//   - joinCloudPath 的回归基线（prefix="" 与 prefix="/" 与改前行为一致）；
//   - 云端本来就有名字含反斜杠的条目：别名风险实证。
package sync

import (
	"strings"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestQANormalizeIdempotent 四种组合 + 幂等性。
func TestQANormalizeIdempotent(t *testing.T) {
	inputs := []string{
		"", "/", "//", `\`, `\\`,
		"a/b/c.pdf",
		`a\b\c.pdf`,
		`a\\b//c///d`,
		"/leading/slash",
		`WorkFlow\Work\项目\x.pdf`,
		"docs/",
		`docs\`,
		"docs//x",
	}
	for _, in := range inputs {
		once := normalizeCloudPath(in)
		if twice := normalizeCloudPath(once); twice != once {
			t.Errorf("非幂等：in=%q once=%q twice=%q", in, once, twice)
		}
		if strings.Contains(once, `\`) {
			t.Errorf("归一后仍含反斜杠：in=%q got=%q", in, once)
		}
		// 折叠后的重复分隔符不得残留（前导 "/" 单独保留）。
		body := strings.TrimPrefix(once, "/")
		if strings.Contains(body, "//") {
			t.Errorf("归一后仍含重复分隔符：in=%q got=%q", in, once)
		}
	}
}

// TestQAJoinCloudPathRegressionBaseline prefix="" 与 prefix="/" 两分支与改前一致。
//
// 改前实现：prefix 为空或 "/" → 直接返回 relPath（原样，不做任何归一）。
// 现在这两个分支只多做了「relPath 归一」，因此对已规范的 relPath 必须逐字相等。
func TestQAJoinCloudPathRegressionBaseline(t *testing.T) {
	specs := []string{"a.pdf", "dir/a.pdf", "佛山市12345热线/询价通知书（2026120101）.pdf", "a"}
	for _, rel := range specs {
		if got := joinCloudPath("", rel); got != rel {
			t.Errorf(`joinCloudPath("", %q) = %q，期望原样`, rel, got)
		}
		if got := joinCloudPath("/", rel); got != rel {
			t.Errorf(`joinCloudPath("/", %q) = %q，期望原样`, rel, got)
		}
	}
	// 空前缀 + 空前缀相对路径（根自身）。
	if got := joinCloudPath("", ""); got != "" {
		t.Errorf(`joinCloudPath("", "") = %q，期望空串`, got)
	}
	if got := joinCloudPath("/", ""); got != "" {
		t.Errorf(`joinCloudPath("/", "") = %q，期望空串（与改前一致）`, got)
	}
	// 已知既有边界（与本次改动无关，改前同样如此）：前缀带尾斜杠 + 空 rel → 保留尾斜杠。
	if got := joinCloudPath("docs/", ""); got != "docs/" {
		t.Errorf(`joinCloudPath("docs/", "") = %q，期望 "docs/"（既有行为，非本次回归）`, got)
	}
}

// TestQAJoinCloudPathCombinations 前导/尾斜杠四种组合唯一且幂等。
func TestQAJoinCloudPathCombinations(t *testing.T) {
	cases := []struct {
		prefix, rel, want string
	}{
		{`WorkFlow\Work`, `项目\a.pdf`, "WorkFlow/Work/项目/a.pdf"},
		{"WorkFlow/Work/", `项目\a.pdf`, "WorkFlow/Work/项目/a.pdf"},
		{`WorkFlow\Work\`, "/项目/a.pdf", "WorkFlow/Work/项目/a.pdf"},
		{"WorkFlow/Work/", "/项目/a.pdf", "WorkFlow/Work/项目/a.pdf"},
		{`\WorkFlow`, `\\项目\\a.pdf`, "/WorkFlow/项目/a.pdf"}, // 前导 "\" 归一为 "/"（保留前导分隔符）
	}
	for _, c := range cases {
		got := joinCloudPath(c.prefix, c.rel)
		if got != c.want {
			t.Errorf("joinCloudPath(%q,%q) = %q，期望 %q", c.prefix, c.rel, got, c.want)
		}
		if norm := normalizeCloudPath(got); norm != got {
			t.Errorf("结果不幂等：%q → %q", got, norm)
		}
	}
}

// TestQANewSyncTaskDownloadEmptyCloudPrefix download + 云端前缀为空（根目录）：
// 云端 src 归一，本地 dst 一个字都不能动。
func TestQANewSyncTaskDownloadEmptyCloudPrefix(t *testing.T) {
	root := &model.SyncRoot{ID: "r1", AccountID: "acc1", LocalPath: `D:\同步盘`}
	localDst := `D:\同步盘\报告\2026\最终.pdf`
	task := NewSyncTask(model.TransferDownload, root, `报告\2026\最终.pdf`,
		`报告\2026\最终.pdf`, nil, `报告\2026\最终.pdf`, localDst, 506886)

	if task.SrcPath != "报告/2026/最终.pdf" {
		t.Errorf("download 的云端 src 应归一：%q", task.SrcPath)
	}
	if task.DstPath != localDst {
		t.Errorf("download 的本地 dst 被改写：%q（期望 %q）", task.DstPath, localDst)
	}
}

// TestQANewSyncTaskMkdirKeepsLocalSide mkdir：dst 在云端要归一，src 属本地不得动。
func TestQANewSyncTaskMkdirKeepsLocalSide(t *testing.T) {
	root := &model.SyncRoot{ID: "r1", AccountID: "acc1", LocalPath: `D:\同步盘`}
	localSrc := `D:\同步盘\新目录`
	task := NewSyncTask(model.TransferMkdir, root, `新目录`, `WorkFlow\新目录`, nil, localSrc, `WorkFlow\新目录`, 0)

	if task.DstPath != "WorkFlow/新目录" {
		t.Errorf("mkdir 的云端 dst 应归一：%q", task.DstPath)
	}
	if task.SrcPath != localSrc {
		t.Errorf("mkdir 的本地 src 被改写：%q（期望 %q）", task.SrcPath, localSrc)
	}
}

// TestQANewSyncTaskUploadEmptyCloudPrefix upload + 前缀为空：dst 归一，src 原样。
func TestQANewSyncTaskUploadEmptyCloudPrefix(t *testing.T) {
	root := &model.SyncRoot{ID: "r1", AccountID: "acc1", LocalPath: `D:\同步盘`}
	localSrc := `D:\同步盘\Work\a.pdf`
	task := NewSyncTask(model.TransferUpload, root, `Work\a.pdf`, `Work\a.pdf`, nil,
		localSrc, `Work\a.pdf`, 506886)

	if task.DstPath != "Work/a.pdf" {
		t.Errorf("upload 的云端 dst 应归一：%q", task.DstPath)
	}
	if task.SrcPath != localSrc {
		t.Errorf("upload 的本地 src 被改写：%q（期望 %q）", task.SrcPath, localSrc)
	}
	if !strings.Contains(task.SrcPath, `\`) {
		t.Errorf("本地路径必须保留 Windows 反斜杠：%q", task.SrcPath)
	}
}

// TestQACloudNameWithBackslashAliasing 实证「云端条目名字里真含 \」的别名风险：
// 归一会把 a\b.pdf 视作 a/b.pdf —— 若云端两者同时存在，它们的 sync 键相同。
//
// 结论（写进断言只是把风险量化，不是缺陷判定）：
//   - 「本地→云端」方向不会产出这种名字，但**原因不是平台限制**：Windows 本地
//     表示不了含 "\" 的文件名（它是分隔符），而 Linux/macOS 本地**允许**；
//     真正的保险是归一时机——本产品在上传/建目录**写云端之前**就已归一，
//     于是含 "\" 的本地名只会被传到 "a/b.pdf"。
//   - 因此这种名字只可能由网页端/其他客户端造出；一旦存在，归一会让它
//     **被当成子目录路径**，与真实存在的 a/b.pdf 同键（nodes / sync_state
//     互相覆盖）。措辞已与 CONTRACT-DELTA #36（4eb8155 更正）对齐。
func TestQACloudNameWithBackslashAliasing(t *testing.T) {
	backslashName := `a\b.pdf`
	slashPath := "a/b.pdf"

	if normalizeCloudPath(backslashName) != slashPath {
		t.Fatalf("归一结果变了：%q", normalizeCloudPath(backslashName))
	}
	if joinCloudPath("prefix", backslashName) != joinCloudPath("prefix", slashPath) {
		t.Fatalf("两个不同云端条目被映射到不同路径，风险不成立")
	}
	t.Logf("别名风险成立：云端条目 %q 与 %q 归一后同为 %q（键碰撞、互相覆盖）",
		backslashName, slashPath, slug(joinCloudPath("prefix", slashPath)))
}

// slug 只是日志用（避免 %q 里反斜杠太多难读）。
func slug(s string) string { return strings.ReplaceAll(s, `\`, "<BS>") }
