package device

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	watchdogInterval     = 15 * time.Second
	watchdogGrace        = time.Minute
	watchdogCooldown     = 5 * time.Minute
	watchdogFailures     = 3
	watchdogUnit         = "frpc-watchdog.service"
	watchdogUnitPath     = "/etc/systemd/system/" + watchdogUnit
	watchdogLastRecovery = "/run/frp-init/watchdog-last-recovery"
)

type watchdog struct {
	runner     *Runner
	probe      func(context.Context, watchdogProbe) probeResult
	observed   frpcInstance
	configHash string
	since      time.Time
	misses     int
	message    string
}

func newWatchdog(r *Runner) *watchdog {
	client := newWatchdogHTTPClient()
	return &watchdog{runner: r, probe: func(ctx context.Context, cfg watchdogProbe) probeResult {
		return probeFRPC(ctx, client, cfg)
	}}
}

// watchFRPC takes the same operation lock as firstboot/refresh/uninstall, but only for a single check.
func (r *Runner) watchFRPC(ctx context.Context) error {
	w := newWatchdog(r)
	ticker := time.NewTicker(watchdogInterval)
	defer ticker.Stop()
	var lastError string
	for ctx.Err() == nil {
		if err := w.check(ctx); err != nil && ctx.Err() == nil {
			if err.Error() != lastError {
				slog.Warn("FRPC watchdog check failed", "error", err)
			}
			lastError = err.Error()
		} else {
			lastError = ""
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

func (w *watchdog) check(ctx context.Context) (err error) {
	release, err := w.runner.tryOperationLock(ctx)
	if err != nil || release == nil {
		w.misses = 0
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	return w.checkLocked(ctx, time.Now())
}

func (w *watchdog) checkLocked(ctx context.Context, now time.Time) (err error) {
	defer func() {
		if err != nil {
			w.misses = 0
		}
	}()
	r := w.runner
	complete, err := r.marker(FirstBootMarker)
	if err != nil || !complete {
		w.misses = 0
		return err
	}
	pending, err := r.present(RefreshPendingPath)
	if err != nil || pending {
		w.misses = 0
		return err
	}
	cfg, hash, _, err := r.readWatchdogProbe()
	if err != nil {
		return fmt.Errorf("inspect FRPC probe config: %w", err)
	}
	if cfg == nil {
		w.misses = 0
		w.configHash = ""
		w.info("FRPC watchdog skipped checks: no eligible loopback metricsServer")
		return nil
	}
	instance, err := r.watchdogInstance(ctx)
	if err != nil {
		return err
	}
	if instance != w.observed || hash != w.configHash {
		w.observed, w.configHash, w.since, w.misses = instance, hash, now, 0
	}
	// Respect an explicit disable or mask, and never compete with an in-flight job.
	if !instance.eligible() {
		w.misses = 0
		return nil
	}
	if instance.stopped() {
		w.info("FRPC watchdog detected a stopped FRPC service")
		return w.recover(ctx, instance, "start")
	}
	if !instance.running() || now.Sub(w.since) < watchdogGrace {
		return nil
	}
	result := w.probe(ctx, *cfg)
	if err := ctx.Err(); err != nil {
		return err
	}
	switch result {
	case probeHealthy:
		w.misses = 0
		w.info("FRPC watchdog probe is responding")
	case probeMismatch:
		w.misses = 0
		if w.message != "probe-mismatch" {
			slog.Warn("FRPC watchdog received an unexpected /metrics response; verify the metricsServer listener and credentials")
			w.message = "probe-mismatch"
		}
	case probeUnresponsive:
		if w.misses < watchdogFailures {
			w.misses++
			slog.Warn("FRPC watchdog did not receive a local response", "consecutive_failures", w.misses)
		}
		w.message = "probe-unresponsive"
		if w.misses >= watchdogFailures {
			return w.recover(ctx, instance, "restart")
		}
	}
	return nil
}

func (w *watchdog) info(message string) {
	if w.message != message {
		slog.Info(message)
		w.message = message
	}
}

func (w *watchdog) recover(ctx context.Context, expected frpcInstance, action string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r := w.runner
	current, err := r.watchdogInstance(ctx)
	if err != nil {
		return err
	}
	if current != expected {
		w.misses = 0
		w.info("FRPC watchdog skipped recovery: the service state or process changed")
		return nil
	}
	allowed, err := r.reserveWatchdogRecovery()
	if err != nil {
		return fmt.Errorf("reserve FRPC watchdog recovery: %w", err)
	}
	if !allowed {
		return nil
	}
	w.misses = 0
	slog.Warn("FRPC watchdog requested recovery", "action", action)
	jobCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if err := r.systemctl(jobCtx, action, "--job-mode=fail", "frpc.service"); err != nil {
		return fmt.Errorf("FRPC watchdog %s job failed: %w", action, err)
	}
	slog.Info("FRPC watchdog systemd job completed; local health will be checked again", "action", action)
	return nil
}

// Reserve before submitting the job, including failed attempts. Kernel uptime
// avoids wall-clock jumps and /run preserves the cooldown across watchdog restarts.
func (r *Runner) reserveWatchdogRecovery() (bool, error) {
	contents, err := os.ReadFile(r.path("/proc/uptime"))
	if err != nil {
		return false, fmt.Errorf("read system uptime: %w", err)
	}
	fields := strings.Fields(string(contents))
	if len(fields) < 2 {
		return false, errors.New("invalid system uptime")
	}
	now, err := time.ParseDuration(fields[0] + "s")
	if err != nil || now < 0 {
		return false, errors.New("invalid system uptime")
	}
	saved, err := os.ReadFile(r.path(watchdogLastRecovery))
	if err == nil {
		last, err := time.ParseDuration(strings.TrimSpace(string(saved)))
		if err != nil || last < 0 || last > now {
			return false, errors.New("invalid watchdog cooldown state")
		}
		if now-last < watchdogCooldown {
			return false, nil
		}
	} else if !genuinelyMissing(err) {
		return false, err
	}
	if err := r.write(watchdogLastRecovery, []byte(now.String()+"\n"), 0600); err != nil {
		return false, err
	}
	return true, nil
}

type frpcInstance struct {
	UnitStatus
	sub, invocation string
	pid             uint64
}

func (i frpcInstance) eligible() bool {
	return i.LoadState == "loaded" && (i.UnitFileState == "enabled" || i.UnitFileState == "enabled-runtime")
}

func (i frpcInstance) running() bool {
	return i.ActiveState == "active" && i.sub == "running" && i.pid > 0 && i.invocation != ""
}

func (i frpcInstance) stopped() bool {
	return i.pid == 0 && ((i.ActiveState == "inactive" && i.sub == "dead") || (i.ActiveState == "failed" && i.sub == "failed"))
}

func (r *Runner) watchdogInstance(ctx context.Context) (frpcInstance, error) {
	showCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := r.command(showCtx, "", "systemctl", "show", "--all",
		"--property=LoadState,ActiveState,UnitFileState,SubState,MainPID,InvocationID", "frpc.service")
	if err != nil {
		return frpcInstance{}, fmt.Errorf("inspect FRPC watchdog target: %w", err)
	}
	fields := make(map[string]string, 6)
	for _, line := range strings.Split(out, "\n") {
		if name, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			fields[name] = value
		}
	}
	invocation, hasInvocation := fields["InvocationID"]
	pid, err := strconv.ParseUint(fields["MainPID"], 10, 32)
	if err != nil || !hasInvocation || fields["LoadState"] == "" || fields["ActiveState"] == "" || fields["SubState"] == "" {
		return frpcInstance{}, errors.New("inspect FRPC watchdog target: incomplete systemd properties")
	}
	unitFile, ok := fields["UnitFileState"]
	if !ok {
		return frpcInstance{}, errors.New("inspect FRPC watchdog target: missing UnitFileState")
	}
	if pid > 0 && fields["SubState"] == "running" && (len(invocation) != 32 || invocation == strings.Repeat("0", 32)) {
		return frpcInstance{}, errors.New("inspect FRPC watchdog target: missing process invocation ID")
	}
	return frpcInstance{
		UnitStatus: UnitStatus{LoadState: fields["LoadState"], ActiveState: fields["ActiveState"], UnitFileState: unitFile},
		sub:        fields["SubState"], invocation: invocation, pid: pid,
	}, nil
}
