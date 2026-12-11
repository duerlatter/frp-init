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

	"frp-init/internal/firstboot"
)

// main 校验子命令与 root 权限，加载配置后交由 Runner 执行具体流程。
func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: frp-init <firstrun|firstboot|refresh|uninstall> [-config /etc/frp-init/config.json]")
		os.Exit(2)
	}
	mode := os.Args[1]
	flags := flag.NewFlagSet(mode, flag.ExitOnError)
	configPath := flags.String("config", firstboot.ConfigPath, "device configuration")
	_ = flags.Parse(os.Args[2:])
	if os.Geteuid() != 0 {
		slog.Error("frp-init must run as root")
		os.Exit(1)
	}
	runner := firstboot.NewRunner()
	// 卸载必须在配置文件损坏或已丢失时仍可执行，因此不依赖配置加载。
	if mode != "uninstall" {
		config, err := firstboot.LoadConfig(*configPath)
		if err != nil {
			slog.Error("load config", "error", err)
			os.Exit(1)
		}
		runner.Config = config
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runner.Run(ctx, mode); err != nil {
		slog.Error("frp-init failed", "mode", mode, "error", err)
		os.Exit(1)
	}
}
