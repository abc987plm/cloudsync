// SPDX-License-Identifier: AGPL-3.0-or-later
// qa_m3_mounts_e2e_test.go —— 挂载端点的全链路取证（M3 V3/V5 的集成面）。
//
// 为什么需要这一层：单看 api 层（注入桩）只能证明"字段会被序列化"，
// 单看 store 层（SQL）只能证明"口径算得对"，两者之间的**接线**（适配器把
// Mount.cacheUsed 现算并回填、把 *int64 的 nil 一路传成"不改"）没有任何一层覆盖。
// 这里用真实的 api.Handler → api.MountsAPI → mountManagerAdapter → mount.Manager →
// SQLite 把整条链路走一遍，同时断言**库里的值**与**HTTP 响应里的值**。
//
// 环境限制：本机 CGO_ENABLED=0 无 WinFsp，`mount.Manager.Create/Mount` 会返回
// ErrNotBuilt（hostBuilt=false），故 POST /mounts 与 /mounts/{id}/mount 的
// **全链路**不在此验证（api 层已用注入桩覆盖其 wire 契约）。
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/cloudsync/drive/internal/api"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/mount"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// qaM3E2EDB 打开临时索引库并写入一个带账号的最小环境（cache_entries/mounts 有外键）。
func qaM3E2EDB(t *testing.T) (*sqlite.DB, string) {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{
		Path: filepath.Join(t.TempDir(), "index.db")})
	if err != nil {
		t.Fatalf("打开索引库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	caps := model.Capability{DriveID: "qa-e2e", ChunkSizeAlignment: 1}.Normalize()
	if err := db.UpsertDrive(ctx, "qa-e2e", "QA E2E 驱动", "1.0.0", caps); err != nil {
		t.Fatalf("写入驱动镜像失败: %v", err)
	}
	acc := &model.Account{ID: "qa-acc1", DriveID: "qa-e2e", Alias: "QA E2E"}
	if err := db.Accounts().Create(ctx, acc); err != nil {
		t.Fatalf("创建账号失败: %v", err)
	}
	return db, acc.ID
}

// qaM3E2EHandler 装配"真实适配器 + 真实挂载管理器 + 真实 SQLite"的 api.Handler。
func qaM3E2EHandler(t *testing.T, db *sqlite.DB) http.Handler {
	t.Helper()
	mgr, err := mount.NewDefaultManager(db.Mounts(), t.TempDir(), nil, nil, nil)
	if err != nil {
		t.Fatalf("构造挂载管理器失败: %v", err)
	}
	srv := api.New(api.Options{
		MountsAPI: &mountManagerAdapter{mgr: mgr, store: db},
	})
	return srv.Handler()
}

// qaM3E2EDo 发一次真实 HTTP 请求，断言 200/SYS 成功并返回 data 片段。
func qaM3E2EDo(t *testing.T, h http.Handler, method, target string, body any) json.RawMessage {
	t.Helper()
	var raw []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求体失败: %v", err)
		}
		raw = b
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(raw))
	req.Header.Set("X-CSD-Request", "1")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var env struct {
		Code json.RawMessage `json:"code"`
		Data json.RawMessage `json:"data"`
		Msg  string          `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("%s %s 响应不是 Envelope: %v（原始 %s）", method, target, err, rec.Body.String())
	}
	if rec.Code != http.StatusOK || string(bytes.TrimSpace(env.Code)) != "0" {
		t.Fatalf("%s %s = %d/%s（%s）", method, target, rec.Code, string(env.Code), env.Msg)
	}
	return env.Data
}

// qaM3E2EFields 把 JSON 对象解成字段名 → 值。
func qaM3E2EFields(t *testing.T, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("不是 JSON 对象: %v（原始 %s）", err, raw)
	}
	return m
}

// qaM3E2EInt 取整数字段（同时断言 JSON 类型是 number）。
func qaM3E2EInt(t *testing.T, m map[string]json.RawMessage, name string) int64 {
	t.Helper()
	raw, ok := m[name]
	if !ok {
		t.Fatalf("缺字段 %q", name)
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("字段 %q 不是 JSON 整数: %v", name, err)
	}
	return v
}

// qaM3E2EBool 取布尔字段。
func qaM3E2EBool(t *testing.T, m map[string]json.RawMessage, name string) bool {
	t.Helper()
	raw, ok := m[name]
	if !ok {
		t.Fatalf("缺字段 %q", name)
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("字段 %q 不是布尔值: %v", name, err)
	}
	return v
}

// qaM3E2ESeedCache 写一条 节点 + 已缓存条目（bytes 即该条目的占用）。
func qaM3E2ESeedCache(t *testing.T, db *sqlite.DB, accountID, relPath, key string, bytesOnDisk int64) {
	t.Helper()
	ctx := context.Background()
	name := relPath
	for i := len(relPath) - 1; i >= 0; i-- {
		if relPath[i] == '/' {
			name = relPath[i+1:]
			break
		}
	}
	nodeID, err := db.Nodes().Upsert(ctx,
		&model.Node{AccountID: accountID, RelPath: relPath, Name: name, Size: bytesOnDisk})
	if err != nil {
		t.Fatalf("写入节点 %q 失败: %v", relPath, err)
	}
	entry := &model.CacheEntry{
		KeyHash: key, AccountID: accountID, CloudID: key, NodeID: &nodeID,
		Version: "v1", Size: bytesOnDisk, State: model.CacheCached,
		StorePath: "qa/" + key + ".data", BlockSize: model.DefaultBlockSize,
		BytesOnDisk: bytesOnDisk, CreatedAt: 1, UpdatedAt: 1,
	}
	if err := db.CacheEntries().Upsert(ctx, entry); err != nil {
		t.Fatalf("写入缓存条目 %s 失败: %v", key, err)
	}
}

// TestQA_M3_E2E_MountCacheUsedAndNilSemantics 按"只读 → 逐个 PATCH"顺序推进。
// 顺序是有意的：每一步都依赖上一步留在库里的值，能抓出"PATCH 顺手改写别的字段"。
func TestQA_M3_E2E_MountCacheUsedAndNilSemantics(t *testing.T) {
	db, acc := qaM3E2EDB(t)
	// docs 子树 100+200=300；docs2 是兄弟目录（诱饵，不得计入）。
	qaM3E2ESeedCache(t, db, acc, "docs", "e-docs", 100)
	qaM3E2ESeedCache(t, db, acc, "docs/a", "e-docs-a", 200)
	qaM3E2ESeedCache(t, db, acc, "docs2/c", "e-docs2-c", 800)
	if err := db.Mounts().Upsert(context.Background(), &model.Mount{
		ID: "m-e2e", AccountID: acc, CloudRelPath: "docs", DriveLetter: "Y",
		VolumeLabel: "QA", Mode: model.MountModeRW, AutoMount: true,
		FallbackLetters: "Y,Z", CacheLimit: 5 << 30, State: model.MountUnmounted,
		LastOnlineAt: 1700000000000, CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("写入挂载配置失败: %v", err)
	}
	h := qaM3E2EHandler(t, db)
	base := "/api/" + api.APIVersion
	ctx := context.Background()

	t.Run("GET /mounts：cacheUsed 走真实 SQL 汇总（docs 子树 300，不含 docs2）", func(t *testing.T) {
		data := qaM3E2EDo(t, h, http.MethodGet, base+"/mounts", nil)
		var rows []json.RawMessage
		if err := json.Unmarshal(data, &rows); err != nil || len(rows) != 1 {
			t.Fatalf("列表解码失败或行数不为 1: err=%v data=%s", err, data)
		}
		m := qaM3E2EFields(t, rows[0])
		if got := qaM3E2EInt(t, m, "cacheUsed"); got != 300 {
			t.Fatalf("cacheUsed = %d，期望 300（docs 100+200，docs2/c 800 不得混入）", got)
		}
		if got := qaM3E2EInt(t, m, "cacheLimit"); got != 5<<30 {
			t.Fatalf("cacheLimit = %d，期望 5GiB", got)
		}
		if !qaM3E2EBool(t, m, "autoMount") {
			t.Fatal("autoMount = false，期望落库值 true")
		}
		if got := qaM3E2EInt(t, m, "lastOnlineAt"); got != 1700000000000 {
			t.Fatalf("lastOnlineAt = %d，期望 1700000000000", got)
		}
	})

	t.Run("PATCH 只改 mode：库里的 cacheLimit/autoMount/fallbackLetters 一律不变", func(t *testing.T) {
		data := qaM3E2EDo(t, h, http.MethodPatch, base+"/mounts/m-e2e",
			map[string]any{"mode": "ro"})
		m := qaM3E2EFields(t, data)
		if got := qaM3E2EInt(t, m, "cacheLimit"); got != 5<<30 {
			t.Fatalf("响应 cacheLimit = %d，期望保持 5GiB", got)
		}
		row, err := db.Mounts().Get(ctx, "m-e2e")
		if err != nil {
			t.Fatalf("回读配置失败: %v", err)
		}
		if row.CacheLimit != 5<<30 {
			t.Fatalf("库里的 cache_limit = %d，期望 5GiB（nil 即不改）", row.CacheLimit)
		}
		if !row.AutoMount {
			t.Fatal("库里的 auto_mount 被改成了 false")
		}
		if row.FallbackLetters != "Y,Z" {
			t.Fatalf("库里的 fallback_letters = %q，期望保持 Y,Z", row.FallbackLetters)
		}
		if row.Mode != model.MountModeRO {
			t.Fatalf("库里的 mode = %q，期望 ro", row.Mode)
		}
		if row.CacheUsed != 0 {
			t.Fatalf("持久化结构里不该有派生值 CacheUsed=%d（应由适配器现算）", row.CacheUsed)
		}
	})

	t.Run("PATCH 显式 cacheLimit：库与响应同步生效", func(t *testing.T) {
		data := qaM3E2EDo(t, h, http.MethodPatch, base+"/mounts/m-e2e",
			map[string]any{"cacheLimit": int64(1024)})
		if got := qaM3E2EInt(t, qaM3E2EFields(t, data), "cacheLimit"); got != 1024 {
			t.Fatalf("响应 cacheLimit = %d，期望 1024", got)
		}
		row, err := db.Mounts().Get(ctx, "m-e2e")
		if err != nil {
			t.Fatalf("回读配置失败: %v", err)
		}
		if row.CacheLimit != 1024 {
			t.Fatalf("库里的 cache_limit = %d，期望 1024", row.CacheLimit)
		}
	})

	t.Run("PATCH autoMount=false 生效，且后续 PATCH 不传时不被改写", func(t *testing.T) {
		qaM3E2EDo(t, h, http.MethodPatch, base+"/mounts/m-e2e",
			map[string]any{"autoMount": false})
		row, err := db.Mounts().Get(ctx, "m-e2e")
		if err != nil {
			t.Fatalf("回读配置失败: %v", err)
		}
		if row.AutoMount {
			t.Fatal("显式 autoMount=false 未落库")
		}
		// 再发一次不含 autoMount 的 PATCH：false 必须保持 false（不被"缺省 true"反向覆盖）。
		qaM3E2EDo(t, h, http.MethodPatch, base+"/mounts/m-e2e",
			map[string]any{"volumeLabel": "改名"})
		row, err = db.Mounts().Get(ctx, "m-e2e")
		if err != nil {
			t.Fatalf("回读配置失败: %v", err)
		}
		if row.AutoMount {
			t.Fatal("不含 autoMount 的 PATCH 把 false 改回了 true")
		}
		if row.VolumeLabel != "改名" {
			t.Fatalf("volumeLabel = %q，期望 改名", row.VolumeLabel)
		}
	})
}
