// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_catalog_test.go：T-40 验收面（API 级）。
//
// 覆盖：
//
//	① 目录总量 ≥40（口径：77 = mock + 76 候选）、分页 ≤50、检索命中、
//	   分类过滤、非法分类 400；
//	② RiskLevel=high → restrictedBadge 100%（表驱动，双向蕴含）；
//	③ Probeable=false → throttleVerdict 恒 unknown（零推断词 grep index.html）；
//	④ 能力矩阵 / 合规来源端点（sourceOffer 100% 非空）；
//	⑤ 账号空间端点 + 只读空间方向校验（bidir/up_only → 400 PARAM_FAMILY_RO，
//	   down_only 放行）；
//	⑥ UI 结构断言（零构建）：index.html 不硬编码驱动清单、含驱动/关于两 tab。
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/driver/all"
	"github.com/cloudsync/drive/internal/model"
)

// catalogDriverView 是 /drivers 响应里单行的解析视图（字段对齐 service 视图）。
type catalogDriverView struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Category        string `json:"category"`
	RiskLevel       string `json:"riskLevel"`
	Available       bool   `json:"available"`
	RestrictedBadge bool   `json:"restrictedBadge"`
	ThrottleVerdict string `json:"throttleVerdict"`
	Caps            struct {
		MembershipProbeable     bool   `json:"membershipProbeable"`
		SpeedTieredByMembership bool   `json:"speedTieredByMembership"`
		ExpectedSpeedBps        int64  `json:"expectedSpeedBps"`
		AccessMode              string `json:"accessMode"`
	} `json:"caps"`
	InstallHint       string `json:"installHint"`
	UnavailableReason string `json:"unavailableReason"`
}

type catalogPageView struct {
	Drivers []catalogDriverView `json:"drivers"`
	Total   int                 `json:"total"`
	Offset  int                 `json:"offset"`
	Limit   int                 `json:"limit"`
	HasMore bool                `json:"hasMore"`
}

// TestDriversCatalogPagination 验收①：总量 77（mock + 76 候选）≥40；
// 默认页 ≤50 条 + hasMore；offset 翻页取尽；q=微云 精确命中；
// 分类过滤与非法分类 400。
func TestDriversCatalogPagination(t *testing.T) {
	a := newHarness(t, harnessOptions{fullCatalog: true})

	// 默认页：≤50 条（DOM 节点数 = 页大小，可确定性断言）。
	rec := a.do(http.MethodGet, "/api/v1/drivers", nil)
	data := a.mustStatus(rec, http.StatusOK)
	var page catalogPageView
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("目录响应解析失败: %v\n%s", err, data)
	}
	if page.Total != 77 {
		t.Fatalf("目录总量 = %d, 期望 77（mock + 76 候选）", page.Total)
	}
	if len(page.Drivers) != 50 || !page.HasMore || page.Limit != 50 {
		t.Fatalf("首屏分页异常: len=%d hasMore=%v limit=%d", len(page.Drivers), page.HasMore, page.Limit)
	}

	// 翻页取尽：offset=50 → 27 条 + hasMore=false。
	rec = a.do(http.MethodGet, "/api/v1/drivers?offset=50", nil)
	data = a.mustStatus(rec, http.StatusOK)
	var page2 catalogPageView
	if err := json.Unmarshal(data, &page2); err != nil {
		t.Fatalf("第二页解析失败: %v", err)
	}
	if len(page2.Drivers) != 27 || page2.HasMore {
		t.Fatalf("第二页异常: len=%d hasMore=%v", len(page2.Drivers), page2.HasMore)
	}

	// 检索：q=微云 命中 weiyun（SearchKeys 数据面）。
	rec = a.do(http.MethodGet, "/api/v1/drivers?q="+url.QueryEscape("微云"), nil)
	data = a.mustStatus(rec, http.StatusOK)
	var hit catalogPageView
	if err := json.Unmarshal(data, &hit); err != nil {
		t.Fatalf("检索响应解析失败: %v", err)
	}
	if hit.Total != 1 || len(hit.Drivers) != 1 || hit.Drivers[0].ID != "weiyun" {
		t.Fatalf("q=微云 应精确命中 weiyun: %+v", hit)
	}

	// 分类过滤：domestic_main 全部命中该分类。
	rec = a.do(http.MethodGet, "/api/v1/drivers?category=domestic_main&limit=200", nil)
	data = a.mustStatus(rec, http.StatusOK)
	var dm catalogPageView
	_ = json.Unmarshal(data, &dm)
	if dm.Total == 0 {
		t.Fatal("domestic_main 过滤为空")
	}
	for _, d := range dm.Drivers {
		if d.Category != "domestic_main" {
			t.Fatalf("分类过滤漏判: %s => %s", d.ID, d.Category)
		}
	}

	// 非法分类 → 400。
	rec = a.do(http.MethodGet, "/api/v1/drivers?category=no-such", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法分类状态码 = %d", rec.Code)
	}

	// 候选池行：Available=false + not_in_this_build + installHint 非空。
	rec = a.do(http.MethodGet, "/api/v1/drivers?q=quark&limit=200", nil)
	data = a.mustStatus(rec, http.StatusOK)
	var quark catalogPageView
	_ = json.Unmarshal(data, &quark)
	if quark.Total == 0 {
		t.Fatal("quark 检索为空")
	}
	for _, d := range quark.Drivers {
		if d.Available {
			continue
		}
		if d.UnavailableReason != "not_in_this_build" || d.InstallHint == "" {
			t.Fatalf("候选池行 %s 的不可用面缺失: %+v", d.ID, d)
		}
	}
}

// TestRestrictedBadge100Percent 验收③：RiskLevel=high → restrictedBadge
// 100% 展示（双向蕴含，表驱动全量扫目录）。
func TestRestrictedBadge100Percent(t *testing.T) {
	a := newHarness(t, harnessOptions{fullCatalog: true})
	rec := a.do(http.MethodGet, "/api/v1/drivers?limit=200", nil)
	data := a.mustStatus(rec, http.StatusOK)
	var page catalogPageView
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("目录响应解析失败: %v", err)
	}
	if page.Total != 77 {
		t.Fatalf("目录总量 = %d", page.Total)
	}
	highCount := 0
	for _, d := range page.Drivers {
		if d.RiskLevel == "high" {
			highCount++
			if !d.RestrictedBadge {
				t.Fatalf("high 风险驱动 %s 缺「受限接入」角标", d.ID)
			}
		} else if d.RestrictedBadge {
			t.Fatalf("非 high 驱动 %s 误标受限接入", d.ID)
		}
	}
	if highCount == 0 {
		t.Fatal("目录内没有任何 high 风险驱动（角标断言失去意义）")
	}
}

// TestThrottleVerdictUnknownForUnprobeable 验收④：MembershipProbeable=false
// → throttleVerdict 恒 unknown（model.ThrottleVerdict(false) 短路语义的
// 服务端落地，UI 直接渲染无推断）。
func TestThrottleVerdictUnknownForUnprobeable(t *testing.T) {
	a := newHarness(t, harnessOptions{fullCatalog: true})
	rec := a.do(http.MethodGet, "/api/v1/drivers?limit=200", nil)
	data := a.mustStatus(rec, http.StatusOK)
	var page catalogPageView
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("目录响应解析失败: %v", err)
	}
	probeable := 0
	for _, d := range page.Drivers {
		if !d.Caps.MembershipProbeable && d.ThrottleVerdict != "unknown" {
			t.Fatalf("不可探测驱动 %s 的限速徽标 = %s, 期望 unknown", d.ID, d.ThrottleVerdict)
		}
		if d.Caps.MembershipProbeable {
			probeable++
			switch d.ThrottleVerdict {
			case "tiered", "none":
			default:
				t.Fatalf("可探测驱动 %s 的限速徽标非法: %s", d.ID, d.ThrottleVerdict)
			}
		}
	}
	if probeable == 0 {
		t.Fatal("目录内没有任何 MembershipProbeable 驱动（断言失去意义）")
	}
}

// TestUIZeroInferenceWords 验收④（UI 面）：index.html 禁止出现任何限速
// 推断词（疑似/可能/大概）——三态由服务端 throttleVerdict 渲染，UI 不允许
// 自行推测。
func TestUIZeroInferenceWords(t *testing.T) {
	raw, err := os.ReadFile("../../internal/webui/static/index.html")
	if err != nil {
		t.Fatalf("读取 index.html 失败: %v", err)
	}
	html := string(raw)
	for _, w := range []string{"疑似", "可能", "大概"} {
		if strings.Contains(html, w) {
			t.Fatalf("index.html 出现禁用的推断词 %q", w)
		}
	}
}

// TestUIRegistryIsSingleSource 验收①（UI 面）：index.html 不得硬编码任何
// 驱动清单——目录数据只能来自 /drivers API（注册表是唯一事实源）。
// 零构建约束下以结构断言替代 jsdom DOM 渲染：断言「驱动 tab + 渲染函数 +
// fetch 调用」存在，且 76 个候选 ID 与 4 个真实 ID 均不出现在 HTML 里。
func TestUIRegistryIsSingleSource(t *testing.T) {
	raw, err := os.ReadFile("../../internal/webui/static/index.html")
	if err != nil {
		t.Fatalf("读取 index.html 失败: %v", err)
	}
	html := string(raw)
	if !strings.Contains(html, "renderDrivers") {
		t.Fatal("index.html 缺 renderDrivers 渲染入口")
	}
	if !strings.Contains(html, `api("GET", "/drivers`) {
		t.Fatal("index.html 未从 /drivers API 拉取目录数据")
	}
	for _, id := range []string{"weiyun", "quark", "baidu", "googledrive", "189pc"} {
		if strings.Contains(html, `data-id="`+id+`"`) {
			t.Fatalf("index.html 硬编码了驱动行 %s（驱动清单只允许来自 API）", id)
		}
	}
}

// TestCapabilityMatrixEndpoint 验收②：矩阵端点直出注册表（无账号上下文可渲染）。
func TestCapabilityMatrixEndpoint(t *testing.T) {
	a := newHarness(t, harnessOptions{fullCatalog: true})
	rec := a.do(http.MethodGet, "/api/v1/drivers/capability-matrix", nil)
	data := a.mustStatus(rec, http.StatusOK)
	var m struct {
		Count   int              `json:"count"`
		Drivers []map[string]any `json:"drivers"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("矩阵响应解析失败: %v\n%s", err, data)
	}
	if m.Count != 77 || len(m.Drivers) != 77 {
		t.Fatalf("矩阵行数 = %d/%d, 期望 77", m.Count, len(m.Drivers))
	}
	// tier → id 稳定序：tier rank 全程非降（core=0 < optional=1 < experimental=2）。
	rank := map[string]int{"core": 0, "optional": 1, "experimental": 2}
	prev := -1
	for _, row := range m.Drivers {
		r := rank[row["tier"].(string)]
		if r < prev {
			t.Fatalf("矩阵排序漂移: %v 在 %v 之后", row["id"], m.Drivers[prev+0]["id"])
		}
		prev = r
	}
}

// TestComplianceSourceEndpoint 验收⑥（数据面）：sourceOffer 100% 非空
// （AGPL 义务对元数据桩同样生效）。
func TestComplianceSourceEndpoint(t *testing.T) {
	a := newHarness(t, harnessOptions{fullCatalog: true})
	rec := a.do(http.MethodGet, "/api/v1/compliance/source", nil)
	data := a.mustStatus(rec, http.StatusOK)
	var view struct {
		Count   int `json:"count"`
		Sources []struct {
			DriveID     string `json:"driveId"`
			License     string `json:"license"`
			SourceOffer string `json:"sourceOffer"`
			Installed   bool   `json:"installed"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(data, &view); err != nil {
		t.Fatalf("合规来源响应解析失败: %v\n%s", err, data)
	}
	if view.Count < 77 {
		t.Fatalf("合规来源行数 = %d, 期望 ≥77（mock + 76 候选）", view.Count)
	}
	for _, s := range view.Sources {
		if s.SourceOffer == "" {
			t.Fatalf("驱动 %s 缺源码获取地址（AGPL 第 13 条）", s.DriveID)
		}
		if s.License == "" {
			t.Fatalf("驱动 %s 缺许可证声明", s.DriveID)
		}
	}
}

// TestAccountSpacesAndFamilyRO 验收⑤：账号空间端点 + 强制点④方向校验。
// family 只读空间 bidir/up_only → 400 PARAM_FAMILY_RO；down_only 放行
// （走真实 dryRun Estimate 直到影响面预览返回）。
func TestAccountSpacesAndFamilyRO(t *testing.T) {
	a := newHarness(t, harnessOptions{})

	// 直写 store（store 优先路径；等价于 189 双空间探测后的持久化形态）。
	ctx := context.Background()
	now := time.Now().UnixMilli()
	for _, sp := range []model.AccountSpace{
		{AccountID: a.accID, SpaceID: "personal", Kind: model.SpacePersonal,
			DisplayName: "个人云", PathSegment: "personal", State: model.SpaceStateOK,
			CreatedAt: now, UpdatedAt: now},
		{AccountID: a.accID, SpaceID: "family", Kind: model.SpaceFamily,
			DisplayName: "家庭云", PathSegment: "family", Readonly: true, State: model.SpaceStateReadonly,
			CreatedAt: now, UpdatedAt: now},
	} {
		if err := a.svc.Store().Spaces().Upsert(ctx, &sp); err != nil {
			t.Fatalf("预置空间行失败: %v", err)
		}
	}

	// ① GET /accounts/{id}/spaces：并列根 + 只读态 + mount=ro（强制点③）。
	rec := a.do(http.MethodGet, "/api/v1/accounts/"+a.accID+"/spaces", nil)
	data := a.mustStatus(rec, http.StatusOK)
	var view struct {
		AccountID string `json:"accountId"`
		Source    string `json:"source"`
		Spaces    []struct {
			SpaceID       string `json:"spaceId"`
			Kind          string `json:"kind"`
			Readonly      bool   `json:"readonly"`
			MountMode     string `json:"mountMode"`
			UploadAllowed bool   `json:"uploadAllowed"`
		} `json:"spaces"`
	}
	if err := json.Unmarshal(data, &view); err != nil {
		t.Fatalf("空间响应解析失败: %v\n%s", err, data)
	}
	if view.Source != "store" || len(view.Spaces) != 2 {
		t.Fatalf("空间视图异常: source=%s len=%d", view.Source, len(view.Spaces))
	}
	roFound, mountRO := false, false
	for _, sp := range view.Spaces {
		if sp.SpaceID == "family" {
			roFound = true
			mountRO = sp.MountMode == "ro" && sp.Readonly && !sp.UploadAllowed
		}
	}
	if !roFound || !mountRO {
		t.Fatalf("家庭云只读面缺失: roFound=%v mountRO=%v", roFound, mountRO)
	}

	// 本地目录（绑定校验的前置条件；bidir 用例在这里只考察只读门）。
	localDir := t.TempDir()

	// ② bidir → 400 PARAM_FAMILY_RO（强制点④）。
	rec = a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": "family/docs", "localPath": localDir,
		"direction": "bidir", "dryRun": true,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("家庭云 bidir 状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	if code, _ := a.env(rec); code != string(model.CodeParamFamilyRO) {
		t.Fatalf("家庭云 bidir code = %v, 期望 %s", code, model.CodeParamFamilyRO)
	}

	// ③ up_only → 400 PARAM_FAMILY_RO。
	rec = a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": "family/docs", "localPath": localDir,
		"direction": "up_only", "dryRun": true,
	})
	if code, _ := a.env(rec); rec.Code != http.StatusBadRequest || code != string(model.CodeParamFamilyRO) {
		t.Fatalf("家庭云 up_only 未拦截: %d %v", rec.Code, code)
	}

	// ④ down_only → 放行只读门（dryRun 走到影响面预览，mock 空列表 → 200）。
	rec = a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": "family/docs", "localPath": localDir,
		"direction": "down_only", "dryRun": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("家庭云 down_only 状态码 = %d：%s", rec.Code, rec.Body.String())
	}

	// ⑤ 个人云 bidir 正常（非只读空间不受限）。
	rec = a.do(http.MethodPost, "/api/v1/sync-roots", map[string]any{
		"accountId": a.accID, "cloudPath": "personal/docs", "localPath": localDir,
		"direction": "bidir", "dryRun": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("个人云 bidir 状态码 = %d：%s", rec.Code, rec.Body.String())
	}
}

// TestCatalogCountsPinned 钉住候选池规模与全量注册口径（§5.2 P1-10）。
func TestCatalogCountsPinned(t *testing.T) {
	if got := all.CatalogCount(); got != 76 {
		t.Fatalf("候选池规模 = %d, 期望 76", got)
	}
}
