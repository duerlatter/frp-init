package device

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestOperationLockSerializesAndHonorsCancellation(t *testing.T) {
	r := testRunner(t)
	release, err := r.acquireLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := r.acquireLock(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second operation should wait for lock: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	release, err = r.acquireLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

func TestWatchdogSkipsWhileOperationLockHeld(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, FirstBootMarker, "done")
	mustWrite(t, r, FRPCConfigPath, sampleProbe)
	r.Command = func(context.Context, string, string, ...string) (string, error) {
		t.Fatal("watchdog touched systemd while another device operation held the lock")
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	release, err := r.acquireLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w := newWatchdog(r)
	w.misses = watchdogFailures - 1
	err = errors.Join(w.check(ctx), release())
	if err != nil || w.misses != 0 {
		t.Fatalf("check did not immediately skip and reset failure count: %v", err)
	}
}
