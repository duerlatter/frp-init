// Package device 的首次运行流程在设备本地配置账号、SSH 和后续首启任务。
package device

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"frp-init/internal/units"
)

// FirstRun 幂等执行一次本地初始化；成功标记只在全部配置完成后写入。
func (r *Runner) FirstRun(ctx context.Context) error {
	complete, err := r.marker(FirstRunMarker)
	if err != nil {
		return err
	}
	if complete {
		if err := r.ensureGlobalAlias(); err != nil {
			return err
		}
		bootComplete, err := r.marker(FirstBootMarker)
		if err != nil {
			return err
		}
		if !bootComplete {
			credentialsPresent, err := r.present(CredentialsPath)
			if err != nil {
				return err
			}
			if !credentialsPresent {
				return errors.New("firstrun completed but credentials are missing")
			}
			if _, err := r.credentials(); err != nil {
				return err
			}
			if err := r.enableFirstBootTimer(ctx); err != nil {
				return err
			}
		}
		return r.disableFirstRunUnit(ctx)
	}
	slog.Info("firstrun started")
	c, err := r.credentials()
	if err != nil {
		return err
	}
	if _, err = r.command(ctx, "", "hostnamectl", "set-hostname", c.Hostname); err != nil {
		return err
	}
	if err = r.updateHosts(c.Hostname); err != nil {
		return err
	}
	if _, err = r.command(ctx, "", "timedatectl", "set-timezone", "Asia/Shanghai"); err != nil {
		return err
	}
	// Lite 镜像若已预装 SSH 和 sudo，就不访问软件源；否则由失败重试机制等待软件源可用。
	sshdPresent, err := r.present("/usr/sbin/sshd")
	if err != nil {
		return err
	}
	sudoPresent, err := r.present("/usr/bin/sudo")
	if err != nil {
		return err
	}
	if !sshdPresent || !sudoPresent {
		if _, err = r.command(ctx, "", "apt-get", "update"); err != nil {
			return err
		}
		if _, err = r.command(ctx, "", "apt-get", "install", "-y", "openssh-server", "sudo"); err != nil {
			return err
		}
	}
	// 重试时账号可能已由上一次运行创建，因此先检查再新增。
	if _, err = r.command(ctx, "", "id", "-u", c.Username); err != nil {
		var status interface{ ExitCode() int }
		if !errors.As(err, &status) || status.ExitCode() != 1 {
			return fmt.Errorf("cannot determine whether user %s exists: %w", c.Username, err)
		}
		if _, err = r.command(ctx, "", "useradd", "-m", "-s", "/bin/bash", c.Username); err != nil {
			return err
		}
	}
	if _, err = r.command(ctx, "", "usermod", "-aG", "sudo", c.Username); err != nil {
		return err
	}
	if err = r.secretCommand(ctx, c.Username+":"+c.UserPassword+"\n", "chpasswd"); err != nil {
		return err
	}
	if err = r.secretCommand(ctx, "root:"+c.RootPassword+"\n", "chpasswd"); err != nil {
		return err
	}
	if err = r.write("/etc/sudoers.d/"+c.Username, []byte(c.Username+" ALL=(ALL:ALL) NOPASSWD:ALL\n"), 0440); err != nil {
		return err
	}
	// 独立 drop-in 保留镜像原始配置；root 有密码但禁止直接通过 SSH 登录。
	if err = r.write("/etc/ssh/sshd_config.d/00-frp-init.conf", []byte("PasswordAuthentication yes\nPermitRootLogin no\nClientAliveInterval 60\nClientAliveCountMax 10\nTCPKeepAlive yes\n"), 0644); err != nil {
		return err
	}
	if err = r.ensureGlobalAlias(); err != nil {
		return err
	}
	if _, err = r.command(ctx, "", "/usr/sbin/sshd", "-t"); err != nil {
		return err
	}
	// 除语法外还检查生效值，避免镜像未加载 drop-in 时误认为 SSH 已配置成功。
	settings, err := r.command(ctx, "", "/usr/sbin/sshd", "-T")
	if err != nil {
		return err
	}
	for _, required := range []string{"passwordauthentication yes", "permitrootlogin no", "clientaliveinterval 60", "clientalivecountmax 10", "tcpkeepalive yes"} {
		if !strings.Contains("\n"+settings+"\n", "\n"+required+"\n") {
			return fmt.Errorf("effective SSH configuration missing %q; verify sshd_config includes /etc/ssh/sshd_config.d/*.conf", required)
		}
	}
	sshUnit := "ssh.service"
	if err = r.systemctl(ctx, "enable", sshUnit); err != nil {
		sshUnit = "sshd.service"
		if err = r.systemctl(ctx, "enable", sshUnit); err != nil {
			return err
		}
	}
	if err = r.systemctl(ctx, "restart", sshUnit); err != nil {
		return err
	}
	if err = r.enableFirstBootTimer(ctx); err != nil {
		return err
	}
	// 定时器启用成功后才落完成标记；崩溃重试仍使用同一份凭证。
	if err = r.write(FirstRunMarker, []byte("done\n"), 0600); err != nil {
		return err
	}
	if err = r.disableFirstRunUnit(ctx); err != nil {
		return err
	}
	slog.Info("firstrun completed", "hostname", c.Hostname, "username", c.Username)
	return nil
}

// disableFirstRunUnit 让已写入完成标记的重试继续尝试停用自身，直到单元被停用。
func (r *Runner) disableFirstRunUnit(ctx context.Context) error {
	if err := r.systemctl(ctx, "disable", "frp-init-firstrun.service"); err != nil {
		present, statErr := r.present("/etc/systemd/system/frp-init-firstrun.service")
		if statErr != nil {
			return statErr
		}
		if present {
			return fmt.Errorf("cannot disable first-run service: %w", err)
		}
	}
	return nil
}

func (r *Runner) enableFirstBootTimer(ctx context.Context) error {
	// 由 Go 生成调用自身的 service/timer，不再依赖 firstboot.sh。
	if err := r.write("/etc/systemd/system/firstboot.service", []byte(units.FirstBootUnit), 0644); err != nil {
		return err
	}
	if err := r.write("/etc/systemd/system/firstboot.timer", []byte(units.FirstBootTimer), 0644); err != nil {
		return err
	}
	if err := r.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if err := r.systemctl(ctx, "enable", "--now", "firstboot.timer"); err != nil {
		return err
	}
	return nil
}

// updateHosts 将 127.0.1.1 绑定更新为随机主机名，重复执行不会追加新记录。
func (r *Runner) updateHosts(hostname string) error {
	path := r.path("/etc/hosts")
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	updated := false
	for i, line := range lines {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "127.0.1.1" {
			lines[i] = "127.0.1.1\t" + hostname
			updated = true
		}
	}
	if !updated {
		lines = append(lines, "127.0.1.1\t"+hostname)
	}
	if len(lines) > 0 && lines[0] == "" {
		lines = lines[1:]
	}
	if err = os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("prepare hosts: %w", err)
	}
	return writeAtomic(path, []byte(strings.Join(lines, "\n")+"\n"), 0644)
}
