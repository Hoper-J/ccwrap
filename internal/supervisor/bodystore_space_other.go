//go:build !windows

package supervisor

import (
	"errors"
	"syscall"
)

// isNoSpace reports a write that failed because the filesystem, or the user's
// quota on it, has no room left.
func isNoSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
