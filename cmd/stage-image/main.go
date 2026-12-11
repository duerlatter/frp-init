// Package main 提供 Linux 宿主机上的通用树莓派 rootfs 注入命令入口。
package main

import (
	"flag"
	"log/slog"
	"os"
	"runtime"

	"frp-init/internal/stage"
)

// main 解析注入参数，并要求 Linux root 以保留文件权限和 systemd 链接。
func main() {
	var o stage.Options
	flag.StringVar(&o.RootFS, "rootfs", "", "mounted Raspberry Pi OS root filesystem")
	flag.StringVar(&o.InitBinary, "frp-init", "", "Linux arm64 frp-init binary")
	flag.StringVar(&o.FRPCBinary, "frpc", "", "Linux arm64 frpc binary")
	flag.StringVar(&o.ServerBaseURL, "server-base", "", "FRPC config server HTTPS origin")
	flag.StringVar(&o.CACert, "ca-cert", "", "optional PEM CA certificate")
	flag.BoolVar(&o.Replace, "replace", false, "replace differing managed files in an existing image")
	flag.Parse()
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		slog.Error("stage-image must run as root on Linux")
		os.Exit(1)
	}
	if err := stage.Stage(o); err != nil {
		slog.Error("image staging failed", "error", err)
		os.Exit(1)
	}
	slog.Info("image staging complete", "rootfs", o.RootFS)
}
