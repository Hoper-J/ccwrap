//go:build !windows && !darwin && !linux

package procidentity

import (
	"os"
	"os/exec"
	"strconv"
)

// platformObserve, where ccwrap knows no kernel interface to ask, takes the
// start time from ps with the locale and timezone pinned, so that its text
// does not follow the observer's environment.
func platformObserve(pid int) observation {
	if !pidPresent(pid) {
		return observation{}
	}
	cmd := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "lstart=")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	text := normalizeSpaces(string(out))
	if err != nil || text == "" {
		return observation{present: true}
	}
	return observation{present: true, identity: "psutc:" + text}
}
