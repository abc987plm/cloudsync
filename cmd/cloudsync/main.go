// Package main 是 CloudSync Drive 守护进程的入口。
//
// main 只做三件事（其余全在 internal/app）：
//  1. 解析命令行参数（--config / --port / --log-level / --version）；
//  2. 调 app.Run(ctx)；
//  3. 优雅退出：信号 → 取消 ctx → 等待 goroutine ≤5s → 返回退出码。
//
// 禁止在 main 里写业务逻辑；禁止在本文件以外的地方调用 os.Exit。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cloudsync/drive/internal/app"
	"github.com/cloudsync/drive/internal/version"
)

// exitCode 定义进程退出码。
const (
	exitOK = 0
	// exitFailure 是通用失败。
	exitFailure = 1
	// exitAlreadyRunning 是"已有实例在运行"（第二个进程立刻退出）。
	exitAlreadyRunning = 1
	// exitBadUsage 是参数错误。
	exitBadUsage = 2
)

// waitBudget 是等待后台 goroutine 收敛的预算（NFR-27：最多丢 5s）。
const waitBudget = 5 * time.Second

func main() {
	os.Exit(run())
}

// run 是真正的 main 逻辑（独立函数便于 defer 生效与单测）。
func run() int {
	var (
		configPath = flag.String("config", "", "配置文件路径（默认 %APPDATA%\\CloudSyncDrive\\config.json）")
		port       = flag.Int("port", 0, "覆盖 HTTP 端口（0 = 用配置文件的值）")
		logLevel   = flag.String("log-level", "",
			"覆盖日志级别：ERROR/WARN/INFO/DEBUG。日志文件默认写在 %LOCALAPPDATA%\\CloudSyncDrive\\logs，加 --log-console 可同时输出到控制台")
		logConsole = flag.Bool("log-console", false, "日志同时输出到控制台（前台调试用；默认仅写文件）")
		showVer    = flag.Bool("version", false, "打印版本信息后退出")
		selfTest   = flag.Duration("self-test", 0, "启动后运行指定时长即退出（自检/CI 用）")
	)
	flag.Usage = func() {
		_, _ = fmt.Fprintf(flag.CommandLine.Output(),
			"CloudSync Drive %s\n\n用法: cloudsync [选项]\n\n选项:\n", version.String())
		flag.PrintDefaults()
	}
	flag.Parse()

	if *showVer {
		fmt.Printf("CloudSync Drive %s\n", version.String())
		return exitOK
	}
	if *port < 0 || *port > 65535 {
		fmt.Fprintln(os.Stderr, "参数错误：--port 必须在 0–65535 之间")
		return exitBadUsage
	}

	// 信号 → 取消 ctx。SIGINT/SIGTERM 都要接（托盘退出与 Ctrl+C 走同一条路径）。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	done := make(chan error, 1)
	go func() {
		done <- app.Run(ctx, app.Options{
			ConfigPath:       *configPath,
			Port:             *port,
			LogLevel:         *logLevel,
			LogConsole:       *logConsole,
			ExitAfterStartup: *selfTest,
		})
	}()

	select {
	case err := <-done:
		return mapExitCode(err)
	case <-ctx.Done():
		// 收到信号：给 Run 一个收敛窗口（它自己在 Shutdown 里有 15s 预算）。
		select {
		case err := <-done:
			return mapExitCode(err)
		case <-time.After(waitBudget):
			fmt.Fprintln(os.Stderr, "退出超时：部分后台任务未在 5s 内收敛，强制退出")
			return exitFailure
		}
	}
}

// mapExitCode 把错误映射为退出码，并把"已有实例"这一常见情况打印成人话。
func mapExitCode(err error) int {
	if err == nil {
		return exitOK
	}
	if errors.Is(err, app.ErrAlreadyRunning) {
		// 第二个进程必须立刻退出并明确提示（T-01 验收点②）。
		fmt.Fprintln(os.Stderr, "已有实例在运行")
		return exitAlreadyRunning
	}
	fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
	return exitFailure
}
