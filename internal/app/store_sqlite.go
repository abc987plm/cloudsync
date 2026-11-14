package app

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"

	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/store/sqlite"
)

// openSQLiteStore 打开 SQLite 版索引库。
//
// 放在 app 而不是 store 包：store 只定义接口，具体实现的选择属于"装配"决策，
// 由 app 决定用 sqlite（未来可能切 memory 做 -tags mock 构建）。
func openSQLiteStore(ctx context.Context, path string, logger *slog.Logger) (store.Store, error) {
	if logger == nil {
		logger = slog.Default()
	}
	return sqlite.Open(ctx, sqlite.Options{Path: path, Logger: logger})
}

// osDescription 返回人类可读的操作系统描述（写进 /system/info）。
//
// 不追求精确到 build 号（那需要读注册表，属于 P1 诊断项），
// 这里只给出"够用户区分环境"的信息。
func osDescription() string {
	switch runtime.GOOS {
	case "windows":
		return fmt.Sprintf("Windows %s/%s", runtime.GOARCH, runtime.Version())
	case "linux":
		return fmt.Sprintf("Linux %s/%s", runtime.GOARCH, runtime.Version())
	case "darwin":
		return fmt.Sprintf("macOS %s/%s", runtime.GOARCH, runtime.Version())
	default:
		return fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH)
	}
}
