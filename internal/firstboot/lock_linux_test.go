package firstboot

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
