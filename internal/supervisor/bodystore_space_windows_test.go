package supervisor

import (
	"os"
	"syscall"
	"testing"
)

// Windows reports a full disk as ERROR_DISK_FULL (112) or, on a handle,
// ERROR_HANDLE_DISK_FULL (39), never as ENOSPC.
func TestIsNoSpaceKnowsTheWindowsCodes(t *testing.T) {
	for _, code := range []syscall.Errno{112, 39} {
		if !isNoSpace(&os.PathError{Op: "write", Path: "x", Err: code}) {
			t.Errorf("Windows error %d must count as no space", code)
		}
	}
	if isNoSpace(&os.PathError{Op: "write", Path: "x", Err: syscall.ERROR_ACCESS_DENIED}) {
		t.Error("access denied is not a full disk")
	}
}
