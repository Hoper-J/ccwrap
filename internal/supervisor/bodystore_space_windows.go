package supervisor

import (
	"errors"
	"syscall"
)

// Windows reports a full disk with its own error codes; syscall.ENOSPC is
// what portable code (and the tests) use for the same thing.
const (
	errorHandleDiskFull syscall.Errno = 39  // ERROR_HANDLE_DISK_FULL
	errorDiskFull       syscall.Errno = 112 // ERROR_DISK_FULL
)

// isNoSpace reports a write that failed because the disk has no room left.
func isNoSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, errorDiskFull) || errors.Is(err, errorHandleDiskFull)
}
