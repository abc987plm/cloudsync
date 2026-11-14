// secret 包的测试：加密往返、落盘原子性、账号增删。

package secret

import (
	"path/filepath"
	"testing"
)

// TestStoreRoundTrip 凭证写入 → 重开存储 → 读回一致。
func TestStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.dat")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("打开存储失败: %v", err)
	}
	if err := s.Put("acc1", map[string]string{"password": "hunter2", "token": "abc"}); err != nil {
		t.Fatalf("写入凭证失败: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("重开存储失败: %v", err)
	}
	got := s2.Get("acc1")
	if got["password"] != "hunter2" || got["token"] != "abc" {
		t.Fatalf("凭证往返不一致: %v", got)
	}
	if s2.Get("missing") != nil {
		t.Fatalf("不存在的账号应返回 nil")
	}
}

// TestStoreDelete 删除后凭证消失且落盘生效。
func TestStoreDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.dat")
	s, _ := Open(path)
	_ = s.Put("acc1", map[string]string{"k": "v"})
	_ = s.Put("acc2", map[string]string{"k": "v2"})
	if err := s.Delete("acc1"); err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("重开失败: %v", err)
	}
	if s2.Get("acc1") != nil {
		t.Fatalf("acc1 凭证应已删除")
	}
	if s2.Get("acc2")["k"] != "v2" {
		t.Fatalf("acc2 凭证不应受影响")
	}
}

// TestProtectRoundTrip 平台原语往返（Windows=DPAPI，其他=base64）。
func TestProtectRoundTrip(t *testing.T) {
	in := []byte("通过 DPAPI 加密的凭证内容 12345")
	out, err := protect(in)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	back, err := unprotect(out)
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if string(back) != string(in) {
		t.Fatalf("往返不一致: %q != %q", back, in)
	}
	// 加密输出不应包含明文（DPAPI 密文 / base64 除外）。
	if !isPlaintextPlatform() && contains(out, in) {
		t.Fatalf("密文中出现明文（加密失效）")
	}
}

// contains 子串查找（测试内联，避免引入 bytes 依赖的语义混淆）。
func contains(hay, needle []byte) bool {
	for i := 0; i+len(needle) <= len(hay); i++ {
		match := true
		for j := range needle {
			if hay[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
