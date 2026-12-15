// Package device 实现设备端初始化、配置维护与卸载。
package device

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"frp-init/internal/units"
)

// FirstBoot 拉取首次 FRPC 配置并启用服务；未成功前保留凭证供定时器重试。
func (r *Runner) FirstBoot(ctx context.Context) error {
	// 已完成时只补做清理，绝不再次向服务端传输密码。
	complete, err := r.marker(FirstBootMarker)
	if err != nil {
		return err
	}
	if complete {
		return r.finishFirstBoot(ctx)
	}
	ready, err := r.marker(FirstRunMarker)
	if err != nil {
		return err
	}
	if !ready {
		return errors.New("firstrun has not completed")
	}
	slog.Info("firstboot started")
	credentialsPresent, err := r.present(CredentialsPath)
	if err != nil {
		return err
	}
	if !credentialsPresent {
		return errors.New("firstrun completed but temporary credentials are missing; refusing to generate a new identity")
	}
	credentials, err := r.credentials()
	if err != nil {
		return err
	}
	frpcPresent, err := r.present("/usr/local/bin/frpc")
	if err != nil {
		return err
	}
	if !frpcPresent {
		return errors.New("frpc binary is missing")
	}
	version, err := r.requireMetricsFRPC(ctx)
	if err != nil {
		return err
	}
	mac, err := r.macAddress()
	if err != nil {
		return err
	}
	auth := credentials.Username + ":" + credentials.UserPassword + ":" + credentials.RootPassword
	// 旧接口使用三段凭证拼接后的 Basic 头，并以查询参数携带设备标识。
	config, err := r.fetch(ctx, "/api/config/init", mac, credentials.Hostname, version, auth, 3, 3*time.Second)
	if err != nil {
		return err
	}
	if err = r.write(FRPCConfigPath, config, 0600); err != nil {
		return err
	}
	if err = r.write("/etc/systemd/system/frpc.service", []byte(units.FRPCUnit), 0644); err != nil {
		return err
	}
	if err = r.write(watchdogUnitPath, []byte(units.WatchdogUnit), 0644); err != nil {
		return err
	}
	if err = r.write("/etc/systemd/system/refresh_frpc_config.service", []byte(units.RefreshUnit), 0644); err != nil {
		return err
	}
	if err = r.write("/etc/systemd/system/refresh_frpc_config.timer", []byte(units.RefreshTimer), 0644); err != nil {
		return err
	}
	if err = r.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if err = r.systemctl(ctx, "enable", "frpc.service"); err != nil {
		return err
	}
	// 显式重启而非仅 start，确保失败重试时也加载刚写入的配置。
	if err = r.restartAndCheck(ctx); err != nil {
		return err
	}
	if err = r.systemctl(ctx, "enable", "--now", "refresh_frpc_config.timer"); err != nil {
		return err
	}
	if err = r.reconcileWatchdog(ctx); err != nil {
		return err
	}
	// 守护和刷新均等待此标记；任何单元安装失败时保留凭证供首启重试。
	if err = r.write(FirstBootMarker, []byte("done\n"), 0600); err != nil {
		return err
	}
	slog.Info("FRPC initialized", "version", version)
	return r.finishFirstBoot(ctx)
}

// finishFirstBoot 清理临时凭证与首启单元；完成标记存在时再次调用也不会重复发送密码。
func (r *Runner) finishFirstBoot(ctx context.Context) error {
	// 完成标记先于清理写入，因此清理中断后不会再次发送密码。
	if err := r.remove(CredentialsPath); err != nil {
		return err
	}
	if err := r.systemctl(ctx, "disable", "--now", "firstboot.timer"); err != nil {
		present, statErr := r.present("/etc/systemd/system/firstboot.timer")
		if statErr != nil {
			return statErr
		}
		if present {
			return fmt.Errorf("cannot disable firstboot timer: %w", err)
		}
	}
	for _, name := range []string{"/etc/systemd/system/timers.target.wants/firstboot.timer", "/etc/systemd/system/firstboot.timer", "/etc/systemd/system/firstboot.service"} {
		if err := r.remove(name); err != nil {
			return err
		}
	}
	return r.systemctl(ctx, "daemon-reload")
}
