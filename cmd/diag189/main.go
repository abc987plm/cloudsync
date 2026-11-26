// SPDX-License-Identifier: AGPL-3.0-or-later
// cmd/diag189/main.go —— 天翼 189 凭证诊断命令行（B 组 T-41 / B6：薄壳化）。
//
// 判据逻辑已下沉到 internal/service/diag189.go，本文件只负责：
//  1. 解析 flag；2. 打印报告；3. 用结论映射退出码。
//
// 这样做的好处是 CLI 与 `POST /accounts/{id}/diagnose` **共用同一份判据**：
// 以前是两份各自演化的副本，一旦天翼改版就会出现"命令行说可用、界面说失效"。
//
// 用法：
//
//	cloudsync-diag189 --cookie "SSON=xxx; GUID=yyy"
//	cloudsync-diag189 --sessionkey SK --sessionsecret SS [--loginname 189xxxx]
//
// 退出码：0 = 完全可用；1 = 部分可用（如 IP 绑定）；2 = 参数错误；3 = 无效。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/service"
)

func main() {
	cookie := flag.String("cookie", "", `Cookie 串（"k=v; k2=v2"；值支持 URL 编码态）`)
	sessionKey := flag.String("sessionkey", "", "扫码会话 sessionKey（与 --cookie 二选一）")
	sessionSecret := flag.String("sessionsecret", "", "扫码会话 sessionSecret（配 --sessionkey）")
	loginName := flag.String("loginname", "", "登录名（可选；仅展示）")
	timeout := flag.Duration("timeout", 20*time.Second, "HTTP 超时")
	flag.Parse()

	cfg := service.Diag189Config{Timeout: *timeout}
	ctx := context.Background()

	// token 模式：两个键必须成对出现。
	sk, ss := strings.TrimSpace(*sessionKey), strings.TrimSpace(*sessionSecret)
	if sk != "" || ss != "" {
		if sk == "" || ss == "" {
			fmt.Fprintln(os.Stderr, "--sessionkey 与 --sessionsecret 必须同时提供")
			os.Exit(service.DiagExitBadArgs)
		}
		os.Exit(report(service.Probe189Token(ctx, cfg, sk, ss, strings.TrimSpace(*loginName))))
	}
	if strings.TrimSpace(*cookie) == "" {
		fmt.Fprintln(os.Stderr,
			"用法: cloudsync-diag189 --cookie \"SSON=xxx\" 或 --sessionkey SK --sessionsecret SS")
		os.Exit(service.DiagExitBadArgs)
	}
	os.Exit(report(service.Probe189Cookie(ctx, cfg, *cookie)))
}

// report 打印诊断报告并返回退出码。
//
// 打印口径刻意保留旧 CLI 的可读性（[diag] 前缀 + 逐探针一行 + 结论一行）：
// 用户与脚本已经在 grep 这些行，格式不能变。
func report(rep *service.DiagReport) int {
	if rep == nil {
		fmt.Println("[diag] 诊断未产生报告（内部错误）")
		return service.DiagExitInvalid
	}
	fmt.Printf("[diag] 模式=%s 凭证键=%v（值不输出）\n", rep.Mode, rep.CredentialNames)
	for _, c := range rep.Checks {
		ref := ""
		if c.Reference {
			ref = "（参考，不参与结论）"
		}
		fmt.Printf("[diag] %s: HTTP=%d ok=%v%s\n", c.Name, c.HTTPStatus, c.OK, ref)
		if c.Detail != "" {
			fmt.Printf("[diag]   └ %s\n", c.Detail)
		}
	}
	if rep.IPBound {
		fmt.Printf("[diag] IP 绑定: cookiesIp=%s curIp=%s\n", rep.CookiesIP, rep.CurIP)
	}
	fmt.Printf("[diag] 结论(%s, %dms): %s\n", rep.Verdict, rep.ElapsedMs, rep.Message)
	return rep.ExitCode()
}
