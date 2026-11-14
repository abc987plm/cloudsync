// store.go：secrets.dat 的读写（账号 → 凭证 的映射，整文件加密）。
//
// 文件格式：8 字节魔数 + DPAPI 密文（密文内部是 JSON）。
// 魔数用于区分"文件损坏"与"平台降级"，避免误把明文当密文解。

package secret

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/cloudsync/drive/internal/model"
)

// magic 是 secrets.dat 的文件头（"CSDSEC01"）。
var magic = []byte("CSDSEC01")

// Store 是凭证存储（并发安全）。
type Store struct {
	path string

	mu    sync.Mutex
	plain map[string]map[string]string // accountID → credentials
}

// Open 加载（文件不存在时创建空存储）。
func Open(path string) (*Store, error) {
	s := &Store{path: path, plain: map[string]map[string]string{}}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
	case errors.Is(err, os.ErrNotExist):
		return s, nil
	default:
		return nil, model.Wrap(model.CodeStoreIO, err, "读取 secrets.dat 失败")
	}
	if len(raw) == 0 {
		return s, nil
	}
	if len(raw) < len(magic) || string(raw[:len(magic)]) != string(magic) {
		return nil, model.E(model.CodeStoreIO, "secrets.dat 文件头不合法（预期 %q）", string(magic))
	}
	data, err := unprotect(raw[len(magic):])
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &s.plain); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "secrets.dat 内容损坏")
	}
	return s, nil
}

// Get 返回账号凭证（不存在时返回 nil）。
func (s *Store) Get(accountID string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	creds, ok := s.plain[accountID]
	if !ok {
		return nil
	}
	out := make(map[string]string, len(creds))
	for k, v := range creds {
		out[k] = v
	}
	return out
}

// Put 写入账号凭证并立即落盘（凭证丢了的代价是重新授权，宁可多写一次盘）。
func (s *Store) Put(accountID string, creds map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if creds == nil {
		delete(s.plain, accountID)
	} else {
		cp := make(map[string]string, len(creds))
		for k, v := range creds {
			cp[k] = v
		}
		s.plain[accountID] = cp
	}
	return s.flushLocked()
}

// Delete 删除账号凭证（账号删除时必须调用，否则残留凭证成为孤儿）。
func (s *Store) Delete(accountID string) error {
	return s.Put(accountID, nil)
}

// Close 语义上无需操作（每次 Put 都已落盘），保留给装配层的统一关闭签名。
func (s *Store) Close() error { return nil }

// flushLocked 把当前内容加密落盘（调用方须持有 mu）。
func (s *Store) flushLocked() error {
	data, err := json.Marshal(s.plain)
	if err != nil {
		return model.Wrap(model.CodeSysInternal, err, "序列化凭证失败")
	}
	enc, err := protect(data)
	if err != nil {
		return err
	}
	out := append(append([]byte{}, magic...), enc...)
	if dir := filepath.Dir(s.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return model.Wrap(model.CodeStoreIO, err, "创建凭证目录失败")
		}
	}
	// 先写临时文件再原子改名：断电/崩溃不会留下半个 secrets.dat。
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return model.Wrap(model.CodeStoreIO, err, "写入 secrets.dat 失败")
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return model.Wrap(model.CodeStoreIO, err, "替换 secrets.dat 失败")
	}
	return nil
}
