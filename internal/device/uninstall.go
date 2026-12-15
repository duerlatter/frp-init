package device

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"

	"frp-init/internal/config"
)

// Uninstall 幂等移除本工具拥有的程序、配置和 systemd 单元，不删除系统用户。
func (r *Runner) Uninstall(ctx context.Context) error {
	// 停止服务后再删文件；单元不存在时仍继续清理残留文件。
	for _, unit := range []string{watchdogUnit, "firstboot.timer", "refresh_frpc_config.timer", "frpc.service", "frp-init-firstrun.service"} {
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
	// Shared shell startup files are not owned by frp-init; remove only the
	// exact managed blocks before deleting the dedicated alias file.
	if err := r.removeGlobalAliasHooks(); err != nil {
		return err
	}
	var failures []error
	// 同时清除启用单元时创建的符号链接，以处理 systemctl 未能正常禁用的情况。
	for _, name := range []string{
		"/etc/systemd/system/multi-user.target.wants/frp-init-firstrun.service",
		"/etc/systemd/system/multi-user.target.wants/frpc.service",
		"/etc/systemd/system/multi-user.target.wants/" + watchdogUnit,
		"/etc/systemd/system/timers.target.wants/firstboot.timer",
		"/etc/systemd/system/timers.target.wants/refresh_frpc_config.timer",
		"/etc/systemd/system/firstboot.service", "/etc/systemd/system/firstboot.timer",
		"/etc/systemd/system/refresh_frpc_config.service", "/etc/systemd/system/refresh_frpc_config.timer",
		"/etc/systemd/system/frpc.service", "/etc/systemd/system/frp-init-firstrun.service",
		watchdogUnitPath, watchdogLastRecovery,
		"/etc/frp/frpc.toml", "/etc/frp/frpc.toml.bak", RefreshPendingPath, FirstBootMarker,
		config.Path, "/etc/frp-init/ca.pem", CredentialsPath, FirstRunMarker,
		aliasFile,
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
		// 保留含管理员文件的目录；其他删除错误必须保留自身程序以便重试。
		if err := r.remove(name); err != nil && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("remove empty managed directory %s: %w", name, err)
		}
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
