//go:build !linux

package device

import "os"

// Non-Linux builds only run against temporary rootfs fixtures; production
// startup files are changed on Linux, where ownership is preserved.
func preserveStartupOwner(_ string, _ os.FileInfo) error { return nil }
