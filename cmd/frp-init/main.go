// Package main 提供树莓派设备端 frp-init 的首启、配置刷新和卸载命令入口。
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"frp-init/internal/config"
	"frp-init/internal/device"
)

// main 校验子命令与 root 权限；只读 status 不加载配置或进入变更流程。
func main() {
	if len(os.Args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: frp-init <firstrun|firstboot|refresh|uninstall> [-config /etc/frp-init/config.json] | frp-init status")
		os.Exit(2)
	}
	mode := os.Args[1]
	configPath := config.Path
	if mode == "status" {
		if len(os.Args) != 2 {
			_, _ = fmt.Fprintln(os.Stderr, "usage: frp-init status")
			os.Exit(2)
		}
	} else {
		flags := flag.NewFlagSet(mode, flag.ExitOnError)
		flags.StringVar(&configPath, "config", configPath, "device configuration")
		_ = flags.Parse(os.Args[2:])
	}
	if os.Geteuid() != 0 {
		slog.Error("frp-init must run as root")
		os.Exit(1)
	}
	runner := device.NewRunner()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if mode == "status" {
		// 状态采集不依赖配置，也不进入会创建操作锁的变更流程。
		status, err := runner.Status(ctx)
		if _, writeErr := fmt.Fprint(os.Stdout, status.String()); writeErr != nil {
			slog.Error("write status", "error", writeErr)
			os.Exit(1)
		}
		if err != nil {
			slog.Error("inspect status", "error", err)
			os.Exit(1)
		}
		if !status.Healthy {
			os.Exit(1)
		}
		return
	}
	// 卸载必须在配置文件损坏或已丢失时仍可执行，因此不依赖配置加载。
	if mode != "uninstall" {
		loadConfig, err := config.LoadConfig(configPath)
		if err != nil {
			slog.Error("load loadConfig", "error", err)
			os.Exit(1)
		}
		runner.Config = loadConfig
	}
	if err := runner.Run(ctx, mode); err != nil {
		slog.Error("frp-init failed", "mode", mode, "error", err)
		os.Exit(1)
	}
}
