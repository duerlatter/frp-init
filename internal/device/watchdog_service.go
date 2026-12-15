package device

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

func watchdogOff(state UnitStatus) bool {
	stopped := state.ActiveState == "inactive" || state.ActiveState == "failed"
	disabled := state.LoadState == "loaded" && state.UnitFileState == "disabled"
	masked := state.LoadState == "masked" && (state.UnitFileState == "masked" || state.UnitFileState == "masked-runtime")
	return stopped && (disabled || masked)
}

// Reconcile only an installed, managed unit and only after FRPC's configuration
// is committed. This does not rewrite the TOML or convert an old deployment.
func (r *Runner) reconcileWatchdog(ctx context.Context) error {
	installed, err := r.present(watchdogUnitPath)
	if err != nil {
		return fmt.Errorf("inspect FRPC watchdog unit: %w", err)
	}
	if !installed {
		return nil
	}
	probe, _, issue, err := r.readWatchdogProbe()
	if err != nil {
		return fmt.Errorf("inspect FRPC metrics listener: %w", err)
	}
	if issue != "" {
		slog.Warn("FRPC watchdog not eligible", "reason", issue)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	state, err := r.unitStatus(ctx, watchdogUnit)
	if err != nil {
		return err
	}
	matches := watchdogOff
	action := "disable"
	if probe != nil {
		matches = UnitStatus.healthy
		action = "enable"
	}
	if matches(state) {
		return nil
	}
	if err := r.systemctl(ctx, action, "--now", watchdogUnit); err != nil {
		return fmt.Errorf("%s FRPC watchdog: %w", action, err)
	}
	state, err = r.unitStatus(ctx, watchdogUnit)
	if err != nil {
		return err
	}
	if !matches(state) {
		return fmt.Errorf("FRPC watchdog did not reach expected state after %s: load=%s active=%s unit_file=%s",
			action, state.LoadState, state.ActiveState, state.UnitFileState)
	}
	slog.Info("FRPC watchdog reconciled", "action", action)
	return nil
}
