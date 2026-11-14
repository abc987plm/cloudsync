package api

import (
	"context"
	"log/slog"

	"github.com/cloudsync/drive/internal/logx"
)

// logxWithTrace 把 trace_id 注入 context（薄封装，避免 server.go 里到处都是 logx 前缀）。
func logxWithTrace(ctx context.Context, traceID string) context.Context {
	return logx.WithTraceID(ctx, traceID)
}

// logxIntoContext 把请求级 Logger 注入 context。
func logxIntoContext(ctx context.Context, l *slog.Logger) context.Context {
	return logx.IntoContext(ctx, l)
}
