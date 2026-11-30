//go:build !windows

package supervisor

import (
	"os"
	"syscall"
	"testing"
)

// A user over their disk quota is out of room the same way.
func TestIsNoSpaceCountsAnExceededQuota(t *testing.T) {
	if !isNoSpace(&os.PathError{Op: "write", Path: "x", Err: syscall.EDQUOT}) {
		t.Fatal("EDQUOT must count as no space")
	}
}
