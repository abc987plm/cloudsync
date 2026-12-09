// qa38_fallback_test.go —— QA 独立断言（2026-12-10，#38 兼容口径）。
//
// 可选接口的**另一半**必须成立：未实现 store.TransferActiveKeyStore 的存储
// （第三方/测试假存储）仍走旧的 List 路径，语义不变（不报错、不空集）。
// 这一条 engineer 的用例没覆盖：他的 newEnv 用的是真 sqlite（实现了扩展），
// 所以"扩展分支"永远命中，兜底分支是死路——一旦有人把兜底删掉，
// 所有假存储会在生产里静默拿不到在途键（重复入队复发）。
package transport

import (
	"context"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// qa38HideTransfers 只暴露 TransferTaskStore 接口本身的方法，
// 从而**隐藏**底层 sqlite 实现的 ActiveFileKeys（模拟未实现扩展的存储）。
type qa38HideTransfers struct{ store.TransferTaskStore }

// qa38WrapStore 装饰 Store，只替换 Transfers()。
type qa38WrapStore struct {
	*sqlite.DB
	ts qa38HideTransfers
}

func (s qa38WrapStore) Transfers() store.TransferTaskStore { return s.ts }

// TestQA38_FallbackToListWhenExtensionMissing 扩展缺失 → 旧 List 路径兜底。
func TestQA38_FallbackToListWhenExtensionMissing(t *testing.T) {
	env := newEnv(t)
	ctx := context.Background()
	// 落 3 条活动任务（远小于 List 的 1000 行上限，兜底路径能完整取到）。
	for i, k := range []string{"r1:a.txt", "r1:b.txt", "r1:c.txt"} {
		qa38SeedTask(t, env, "fb-"+string(rune('a'+i)), "acc1", k, model.TransferQueued)
	}

	// 同一份库，两个引擎：一个用原 Store（走扩展），一个用隐藏扩展的 Store（走兜底）。
	orig, err := env.e.ActiveFileKeys(ctx, "acc1")
	if err != nil {
		t.Fatalf("扩展路径失败: %v", err)
	}
	wrapped := qa38WrapStore{DB: env.db, ts: qa38HideTransfers{TransferTaskStore: env.db.Transfers()}}
	e2, err := New(Options{Store: wrapped, Drivers: fixedDrivers{d: env.m}, Now: time.Now})
	if err != nil {
		t.Fatalf("构造兜底引擎失败: %v", err)
	}
	fallback, err := e2.ActiveFileKeys(ctx, "acc1")
	if err != nil {
		t.Fatalf("兜底路径不得报错（否则第三方存储全挂）: %v", err)
	}
	if len(fallback) != len(orig) {
		t.Fatalf("兜底与扩展的键集合大小不一致: %d vs %d", len(fallback), len(orig))
	}
	for k := range orig {
		if !fallback[k] {
			t.Fatalf("兜底路径漏了键 %s: %v", k, fallback)
		}
	}
}
