package device

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// UnitStatus 是 systemd 单元的加载、运行和持久启用状态。
type UnitStatus struct {
	LoadState     string
	ActiveState   string
	UnitFileState string
}

func (u UnitStatus) healthy() bool {
	return u.LoadState == "loaded" && u.ActiveState == "active" && u.UnitFileState == "enabled"
}

// StatusReport 是不包含凭证内容的设备即时状态快照。
type StatusReport struct {
	Hostname       string
	FirstRun       string
	FirstBoot      string
	RefreshPending string
	FRPCService    UnitStatus
	RefreshTimer   UnitStatus
	Watchdog       string
	Healthy        bool
}

// String 生成供运维终端阅读的状态摘要，不作为机器解析协议。
func (s StatusReport) String() string {
	overall := "unhealthy"
	if s.Healthy {
		overall = "healthy"
	}
	watchdogState := s.Watchdog
	if watchdogState == "" {
		watchdogState = "not installed"
	}
	return fmt.Sprintf("hostname: %s\n"+
		"firstrun: %s\n"+
		"firstboot: %s\n"+
		"refresh_pending: %s\n"+
		"frpc.service: load=%s active=%s unit_file=%s\n"+
		"refresh_frpc_config.timer: load=%s active=%s unit_file=%s\n"+
		"frpc-watchdog.service: %s\n"+
		"overall: %s\n",
		s.Hostname, s.FirstRun, s.FirstBoot, s.RefreshPending,
		s.FRPCService.LoadState, s.FRPCService.ActiveState, s.FRPCService.UnitFileState,
		s.RefreshTimer.LoadState, s.RefreshTimer.ActiveState, s.RefreshTimer.UnitFileState,
		watchdogState,
		overall)
}

// Status 独立读取各状态项；单项失败时仍保留其他结果供排障，不获取操作锁。
func (r *Runner) Status(ctx context.Context) (StatusReport, error) {
	s := StatusReport{
		Hostname:       "unknown",
		FirstRun:       "unknown",
		FirstBoot:      "unknown",
		RefreshPending: "unknown",
		FRPCService:    unknownUnitStatus(),
		RefreshTimer:   unknownUnitStatus(),
	}
	var failures []error
	if hostname, err := os.Hostname(); err != nil {
		failures = append(failures, fmt.Errorf("read hostname: %w", err))
	} else if hostname == "" {
		failures = append(failures, errors.New("hostname is empty"))
	} else {
		s.Hostname = hostname
	}
	for _, item := range []struct {
		path  string
		value *string
	}{{FirstRunMarker, &s.FirstRun}, {FirstBootMarker, &s.FirstBoot}} {
		complete, err := r.marker(item.path)
		if err != nil {
			failures = append(failures, fmt.Errorf("read %s: %w", item.path, err))
			continue
		}
		if complete {
			*item.value = "complete"
		} else {
			*item.value = "pending"
		}
	}
	if pending, err := r.present(RefreshPendingPath); err != nil {
		failures = append(failures, fmt.Errorf("read %s: %w", RefreshPendingPath, err))
	} else if pending {
		s.RefreshPending = "present"
	} else {
		s.RefreshPending = "none"
	}
	var err error
	s.FRPCService, err = r.unitStatus(ctx, "frpc.service")
	if err != nil {
		failures = append(failures, err)
	}
	s.RefreshTimer, err = r.unitStatus(ctx, "refresh_frpc_config.timer")
	if err != nil {
		failures = append(failures, err)
	}
	s.Watchdog, err = r.watchdogStatus(ctx, s.FirstBoot == "complete" && s.RefreshPending == "none")
	if err != nil {
		failures = append(failures, err)
	}
	s.Healthy = len(failures) == 0 && s.FirstRun == "complete" && s.FirstBoot == "complete" && s.RefreshPending == "none" && s.FRPCService.healthy() && s.RefreshTimer.healthy() && s.Watchdog != "abnormal"
	return s, errors.Join(failures...)
}

func (r *Runner) watchdogStatus(ctx context.Context, ready bool) (string, error) {
	present, err := r.present(watchdogUnitPath)
	if err != nil {
		return "abnormal", fmt.Errorf("inspect watchdog unit file: %w", err)
	}
	if !present {
		return "not installed", nil
	}
	state, err := r.unitStatus(ctx, watchdogUnit)
	if err != nil {
		return "abnormal", err
	}
	if !ready {
		if watchdogOff(state) {
			return "disabled", nil
		}
		return "abnormal", nil
	}
	probe, _, _, err := r.readWatchdogProbe()
	if err != nil {
		return "abnormal", fmt.Errorf("inspect FRPC probe config: %w", err)
	}
	if probe == nil && watchdogOff(state) {
		return "disabled", nil
	}
	if probe != nil && state.healthy() {
		return "running", nil
	}
	return "abnormal", nil
}

func unknownUnitStatus() UnitStatus {
	return UnitStatus{LoadState: "unknown", ActiveState: "unknown", UnitFileState: "unknown"}
}

func (r *Runner) unitStatus(ctx context.Context, name string) (UnitStatus, error) {
	s := unknownUnitStatus()
	out, err := r.command(ctx, "", "systemctl", "show", "--all", "--property=LoadState,ActiveState,UnitFileState", name)
	if err != nil {
		return s, fmt.Errorf("inspect %s: %w", name, err)
	}
	seen := make(map[string]bool, 3)
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		seen[key] = true
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		switch key {
		case "LoadState":
			s.LoadState = value
		case "ActiveState":
			s.ActiveState = value
		case "UnitFileState":
			s.UnitFileState = value
		}
	}
	if !seen["LoadState"] || !seen["ActiveState"] || !seen["UnitFileState"] {
		return s, fmt.Errorf("inspect %s: incomplete systemd properties", name)
	}
	return s, nil
}
