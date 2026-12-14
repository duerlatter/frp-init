//go:build !linux

package device

import (
	"context"
	"errors"
)

func (r *Runner) acquireLock(context.Context) (func() error, error) {
	return nil, errors.New("device operations require Linux")
}
