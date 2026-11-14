// 本文件覆盖 T-05 验收项 4：自签名证书的三段式流程
//
//	首次连接被拒（unknown authority）→ 用户信任指纹后通过 → 指纹变化再拒。
//
// 为什么这条最重要：自建 WebDAV（NAS/群晖/自签 Nextcloud）几乎全是自签证书。
// 如果实现成 InsecureSkipVerify=true 就"能用"，等于把中间人攻击的门永久敞开；
// 而如果只做 CA 链校验，用户就永远连不上自己的 NAS。指纹固定（pinning）是唯一
// 同时满足"可用"与"安全"的路径 —— 且它比 CA 链校验**更严格**（只认这一张证书）。

package webdav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/net/webdav"

	"github.com/cloudsync/drive/internal/model"
)

// newTLSFixture 启动一个自签名证书的 WebDAV 服务端。
func newTLSFixture(t *testing.T) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	h := &webdav.Handler{
		FileSystem: webdav.Dir(dir),
		LockSystem: webdav.NewMemLS(),
		Logger:     func(*http.Request, error) {},
	}
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// certFingerprint 返回服务端证书 DER 的 SHA-256 hex（小写）。
func certFingerprint(srv *httptest.Server) string {
	sum := sha256.Sum256(srv.Certificate().Raw)
	return hex.EncodeToString(sum[:])
}

// tlsConfigOf 构造指向自签服务端的账号配置。
func tlsConfigOf(srv *httptest.Server, fingerprint string) model.AccountConfig {
	return model.AccountConfig{
		AccountID:       "acc-tls",
		DriveID:         DriverID,
		Alias:           "nas",
		Settings:        map[string]string{SettingURL: srv.URL, SettingAuthMode: string(authBasic)},
		Credentials:     map[string]string{CredUser: "u", CredPass: "p"},
		CertFingerprint: fingerprint,
	}
}

// TestSelfSignedCertFlow 对应验收项 4 的完整三段。
func TestSelfSignedCertFlow(t *testing.T) {
	srv := newTLSFixture(t)
	fp := certFingerprint(srv)

	// ① 未信任：CA 链校验失败，必须是 NET_TLS（而不是含混的 NET_RESET）。
	err := New().Init(context.Background(), tlsConfigOf(srv, ""))
	if err == nil {
		t.Fatal("未信任自签证书时必须拒绝连接")
	}
	ae, ok := model.AsAppError(err)
	if !ok {
		t.Fatalf("错误不是 AppError: %T %v", err, err)
	}
	if ae.Code != model.CodeNetTLS {
		t.Fatalf("错误码 = %s，期望 NET_TLS（err=%v）", ae.Code, err)
	}
	if ae.Retryable {
		t.Fatal("证书不受信任不可重试：重试只会无限重连失败")
	}
	if !strings.Contains(strings.ToLower(err.Error()+" "+causeText(ae)), "certificate") &&
		!strings.Contains(strings.ToLower(causeText(ae)), "unknown authority") {
		t.Logf("提示：底层原因文案未包含 certificate/unknown authority，实际 %q", causeText(ae))
	}

	// ② 信任指纹后通过：且必须真的能用（列目录）。
	d := New()
	if err := d.Init(context.Background(), tlsConfigOf(srv, fp)); err != nil {
		t.Fatalf("信任指纹后应连接成功，实际 %v", err)
	}
	defer func() { _ = d.Close() }()
	if _, err := d.List(context.Background(), pathOf(), model.Page{}); err != nil {
		t.Fatalf("信任指纹后 List 应成功: %v", err)
	}

	// ③ 指纹变化（用户信任的证书被换掉了）→ 再次拒绝。
	//    这正是 pinning 的价值：CA 变不了，但中间人可以换一张自签证书。
	tampered := flipHex(fp)
	if tampered == fp {
		t.Fatal("测试自身有 bug：篡改后的指纹与原指纹相同")
	}
	err = New().Init(context.Background(), tlsConfigOf(srv, tampered))
	if err == nil {
		t.Fatal("指纹不匹配时必须拒绝连接（否则 pinning 形同虚设）")
	}
	if code := codeOf(err); code != model.CodeNetTLS {
		t.Fatalf("指纹不匹配的错误码 = %s，期望 NET_TLS", code)
	}
}

// TestFingerprintFormatTolerant 保护"带冒号大写指纹也能用"（用户从浏览器复制）。
func TestFingerprintFormatTolerant(t *testing.T) {
	srv := newTLSFixture(t)
	fp := certFingerprint(srv)
	// 转成浏览器展示形态：大写 + 冒号分隔。
	var b strings.Builder
	for i := 0; i < len(fp); i += 2 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(strings.ToUpper(fp[i : i+2]))
	}
	d := New()
	if err := d.Init(context.Background(), tlsConfigOf(srv, b.String())); err != nil {
		t.Fatalf("带冒号大写的指纹应被接受，实际 %v", err)
	}
	_ = d.Close()
}

// causeText 返回错误的底层原因文案（可能为空）。
func causeText(ae *model.AppError) string {
	if ae == nil || ae.Cause == nil {
		return ""
	}
	return ae.Cause.Error()
}

// flipHex 翻转 hex 串的最后一位（构造"另一个指纹"）。
func flipHex(s string) string {
	if s == "" {
		return "0"
	}
	last := s[len(s)-1]
	repl := byte('0')
	if last == '0' {
		repl = '1'
	}
	return s[:len(s)-1] + string(repl)
}
