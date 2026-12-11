// Package firstboot 的首启和维护流程管理 FRPC 安装、配置更新及卸载。
package firstboot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"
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
	mac, err := r.macAddress()
	if err != nil {
		return err
	}
	version, err := r.version(ctx)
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
	if err = r.write("/etc/systemd/system/frpc.service", []byte(frpcUnit), 0644); err != nil {
		return err
	}
	if err = r.write("/etc/systemd/system/refresh_frpc_config.service", []byte(refreshUnit), 0644); err != nil {
		return err
	}
	if err = r.write("/etc/systemd/system/refresh_frpc_config.timer", []byte(refreshTimer), 0644); err != nil {
		return err
	}
	if err = r.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if err = r.systemctl(ctx, "enable", "frpc.service"); err != nil {
		return err
	}
	// 显式重启而非仅 start，确保失败重试时也加载刚写入的配置。
	if err = r.systemctl(ctx, "restart", "frpc.service"); err != nil {
		return err
	}
	if err = r.sleep(ctx, 2*time.Second); err != nil {
		return err
	}
	if err = r.systemctl(ctx, "is-active", "--quiet", "frpc.service"); err != nil {
		return fmt.Errorf("frpc is not active: %w", err)
	}
	if err = r.systemctl(ctx, "enable", "--now", "refresh_frpc_config.timer"); err != nil {
		return err
	}
	// FRPC 和刷新定时器都已启用后才写标记，随后才删除本地明文凭证。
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

// Refresh 定时获取最新配置；相同内容不重启，变更失败则恢复旧配置。
func (r *Runner) Refresh(ctx context.Context) error {
	complete, err := r.marker(FirstBootMarker)
	if err != nil {
		return err
	}
	if !complete {
		return nil
	}
	// Reconcile interrupted replacement before any network access or equality check.
	if err := r.recoverRefresh(ctx); err != nil {
		return err
	}
	mac, err := r.macAddress()
	if err != nil {
		return err
	}
	version, err := r.version(ctx)
	if err != nil {
		return err
	}
	hostname, err := os.Hostname()
	if err != nil {
		return err
	}
	config, err := r.fetch(ctx, "/api/config/update", mac, hostname, version, "", 5, 10*time.Second)
	if err != nil {
		return err
	}
	old, err := os.ReadFile(r.path(FRPCConfigPath))
	if err != nil {
		return err
	}
	if bytes.Equal(config, old) {
		slog.Info("FRPC config unchanged")
		return nil
	}
	// Backup must be durable before publishing the pending transaction.
	if err = r.write(FRPCConfigPath+".bak", old, 0600); err != nil {
		return err
	}
	pending := refreshTransaction{OldSHA256: digest(old), NewSHA256: digest(config)}
	state, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	if err = r.write(RefreshPendingPath, append(state, '\n'), 0600); err != nil {
		return err
	}
	if err = r.write(FRPCConfigPath, config, 0600); err != nil {
		return err
	}
	err = r.restartAndCheck(ctx)
	if err == nil {
		if clearErr := r.remove(RefreshPendingPath); clearErr != nil {
			return fmt.Errorf("FRPC started but cannot finalize refresh: %w", clearErr)
		}
		slog.Info("FRPC config updated")
		return nil
	}
	if restoreErr := r.recoverRefresh(ctx); restoreErr != nil {
		return errors.Join(fmt.Errorf("new FRPC config failed: %w", err), restoreErr)
	}
	slog.Warn("FRPC config rollback completed")
	return fmt.Errorf("new FRPC config failed; previous config restored: %w", err)
}

type refreshTransaction struct {
	OldSHA256 string `json:"oldSHA256"`
	NewSHA256 string `json:"newSHA256"`
}

func digest(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

func (r *Runner) restartAndCheck(ctx context.Context) error {
	if err := r.systemctl(ctx, "restart", "frpc.service"); err != nil {
		return err
	}
	if err := r.sleep(ctx, 2*time.Second); err != nil {
		return err
	}
	if err := r.systemctl(ctx, "is-active", "--quiet", "frpc.service"); err != nil {
		return fmt.Errorf("frpc is not active: %w", err)
	}
	return nil
}

// recoverRefresh always returns to the last confirmed configuration. The marker
// is removed only after the old service is observed active again.
func (r *Runner) recoverRefresh(ctx context.Context) error {
	state, err := os.ReadFile(r.path(RefreshPendingPath))
	if genuinelyMissing(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var tx refreshTransaction
	if err := json.Unmarshal(state, &tx); err != nil {
		return fmt.Errorf("invalid refresh transaction: %w", err)
	}
	if len(tx.OldSHA256) != 64 || len(tx.NewSHA256) != 64 {
		return errors.New("invalid refresh transaction hashes")
	}
	backup, err := os.ReadFile(r.path(FRPCConfigPath + ".bak"))
	if err != nil {
		return fmt.Errorf("refresh backup unavailable: %w", err)
	}
	if digest(backup) != tx.OldSHA256 {
		return errors.New("refresh backup hash mismatch; preserving recovery files")
	}
	current, err := os.ReadFile(r.path(FRPCConfigPath))
	if err != nil {
		return err
	}
	if digest(current) != tx.OldSHA256 && digest(current) != tx.NewSHA256 {
		return errors.New("FRPC config differs from both refresh versions; preserving recovery files")
	}
	if !bytes.Equal(current, backup) {
		if err := r.write(FRPCConfigPath, backup, 0600); err != nil {
			return fmt.Errorf("rollback write failed: %w", err)
		}
	}
	if err := r.restartAndCheck(ctx); err != nil {
		return fmt.Errorf("rollback service check failed: %w", err)
	}
	if err := r.remove(RefreshPendingPath); err != nil {
		return fmt.Errorf("cannot clear refresh transaction: %w", err)
	}
	return nil
}

// Uninstall 幂等移除本工具拥有的程序、配置和 systemd 单元，不删除系统用户。
func (r *Runner) Uninstall(ctx context.Context) error {
	// 停止服务后再删文件；单元不存在时仍继续清理残留文件。
	for _, unit := range []string{"firstboot.timer", "refresh_frpc_config.timer", "frpc.service", "frp-init-firstrun.service"} {
		stopErr := r.systemctl(ctx, "disable", "--now", unit)
		state, stateErr := r.command(ctx, "", "systemctl", "show", "--property=ActiveState", "--value", unit)
		if stateErr != nil {
			return fmt.Errorf("cannot check %s state: %w", unit, stateErr)
		}
		if state != "inactive" && state != "failed" {
			return fmt.Errorf("%s is not stopped (ActiveState=%q)", unit, state)
		}
		if stopErr != nil {
			// 缺失单元在重复卸载时属于正常情况；但仍在运行的单元绝不能删其程序或配置。
			present, err := r.present("/etc/systemd/system/" + unit)
			if err != nil {
				return err
			}
			if present {
				return fmt.Errorf("cannot confirm %s is stopped: %w", unit, stopErr)
			}
		}
	}
	var failures []error
	// 同时清除启用单元时创建的符号链接，以处理 systemctl 未能正常禁用的情况。
	for _, name := range []string{
		"/etc/systemd/system/multi-user.target.wants/frp-init-firstrun.service",
		"/etc/systemd/system/multi-user.target.wants/frpc.service",
		"/etc/systemd/system/timers.target.wants/firstboot.timer",
		"/etc/systemd/system/timers.target.wants/refresh_frpc_config.timer",
		"/etc/systemd/system/firstboot.service", "/etc/systemd/system/firstboot.timer",
		"/etc/systemd/system/refresh_frpc_config.service", "/etc/systemd/system/refresh_frpc_config.timer",
		"/etc/systemd/system/frpc.service", "/etc/systemd/system/frp-init-firstrun.service",
		"/etc/frp/frpc.toml", "/etc/frp/frpc.toml.bak", RefreshPendingPath, FirstBootMarker,
		ConfigPath, "/etc/frp-init/ca.pem", CredentialsPath, FirstRunMarker,
		"/etc/profile.d/frp-init-aliases.sh",
		"/usr/local/bin/frpc",
	} {
		if err := r.remove(name); err != nil {
			failures = append(failures, fmt.Errorf("remove %s: %w", name, err))
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	for _, name := range []string{"/etc/frp", "/etc/frp-init", "/var/lib/frp-init"} {
		// Keep non-empty directories: they may contain operator-owned files.
		_ = os.Remove(r.path(name))
	}
	if err := r.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	// The executable is last, so any preceding failure remains retryable.
	if err := r.remove("/usr/local/bin/frp-init"); err != nil {
		return err
	}
	return nil
}
