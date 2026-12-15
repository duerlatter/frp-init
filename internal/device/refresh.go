package device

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

// Refresh 定时获取最新配置；相同内容不重启，变更失败则恢复旧配置。
func (r *Runner) Refresh(ctx context.Context) (err error) {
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
	// Reconcile even on equal TOML or a network failure, using the latest
	// confirmed config. A failed watchdog job does not undo a committed refresh.
	confirmed := true
	defer func() {
		if confirmed && ctx.Err() == nil {
			err = errors.Join(err, r.reconcileWatchdog(ctx))
		}
	}()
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
	confirmed = false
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
		confirmed = true
		slog.Info("FRPC config updated")
		return nil
	}
	if restoreErr := r.recoverRefresh(ctx); restoreErr != nil {
		return errors.Join(fmt.Errorf("new FRPC config failed: %w", err), restoreErr)
	}
	confirmed = true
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
