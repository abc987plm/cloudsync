// SPDX-License-Identifier: AGPL-3.0-or-later
// m3_errorcode_qa_test.go —— QA 独立取证：424/400 族允许集合不能被"旧码也对"污染。
//
// 为什么需要这个用例：errors_test.go:29-30 的 SYS_ 允许集合同时含 500/409/424/400，
// 单看集合无法判断 SYS_WINFSP_MISSING / SYS_MAX_MOUNTS 是否还偷偷保留旧值，
// 也无法判断是否有第三个码被误登记成 424/400。这里反过来从 AllCodes 枚举断言
// "SYS_ 族里恰好只有这两个码占 424/400"，把允许集合的宽松性关进笼子。
package model

import (
	"net/http"
	"strings"
	"testing"
)

func TestQA_SysFamily424And400AreExactlyQ3Codes(t *testing.T) {
	status424 := make([]Code, 0)
	status400 := make([]Code, 0)
	for _, code := range AllCodes() {
		if !strings.HasPrefix(string(code), "SYS_") {
			continue
		}
		st, _, _, ok := MetaOf(code)
		if !ok {
			t.Fatalf("SYS_ 码 %s 未登记", code)
		}
		switch st {
		case http.StatusFailedDependency:
			status424 = append(status424, code)
		case http.StatusBadRequest:
			status400 = append(status400, code)
		}
	}
	if len(status424) != 1 || status424[0] != CodeSysWinFspMissing {
		t.Fatalf("SYS_ 族 424 码 = %v，期望恰好 [%s]", status424, CodeSysWinFspMissing)
	}
	if len(status400) != 1 || status400[0] != CodeSysMaxMounts {
		t.Fatalf("SYS_ 族 400 码 = %v，期望恰好 [%s]", status400, CodeSysMaxMounts)
	}

	// 反向护栏：这两个码绝不能同时出现在旧 500/409 上。
	for code, old := range map[Code]int{
		CodeSysWinFspMissing: http.StatusInternalServerError,
		CodeSysMaxMounts:     http.StatusConflict,
	} {
		st, _, _, _ := MetaOf(code)
		if st == old {
			t.Fatalf("%s 仍映射旧状态 %d", code, old)
		}
	}
}
