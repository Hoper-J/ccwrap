//go:build !windows

package procidentity

import (
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// pidPresent reports whether a process holds pid, whoever it belongs to. A
// process that exited and was not reaped yet still does.
func pidPresent(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// legacyStartToken computes pid's start token the way ccwrap up to 0.2.1
// did: ps's lstart text under this process's own locale and timezone. It is
// the only way left to recognise a session one of those releases started.
func legacyStartToken(pid int) (string, bool) {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "lstart=").Output()
	if err != nil {
		return "", false
	}
	text := normalizeSpaces(string(out))
	if text == "" {
		return "", false
	}
	return legacyPrefix + text, true
}

func normalizeSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
