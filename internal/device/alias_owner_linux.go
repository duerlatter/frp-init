package device

import (
	"fmt"
	"os"
	"syscall"
)

// Chown the temporary file before publication; replacing a shared startup
// file must not silently change its owner or group.
func preserveStartupOwner(temp string, original os.FileInfo) error {
	stat, ok := original.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot determine owner of %s", original.Name())
	}
	return os.Chown(temp, int(stat.Uid), int(stat.Gid))
}
