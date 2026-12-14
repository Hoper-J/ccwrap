package procidentity

import (
	"fmt"
	"os"
	"strings"
)

// platformObserve reads pid's start time, in clock ticks after boot, from
// /proc/<pid>/stat.
func platformObserve(pid int) observation {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		// No such process, or no /proc to read.
		return observation{present: pidPresent(pid)}
	}
	// "pid (comm) state ppid ...": comm can hold spaces and parentheses, so
	// the fields are counted from its closing one. state is field 3 and
	// starttime field 22, which are 0 and 19 after it.
	raw := strings.TrimSpace(string(data))
	end := strings.LastIndex(raw, ")")
	if end <= 0 || end+2 > len(raw) {
		return observation{present: true}
	}
	fields := strings.Fields(raw[end+2:])
	if len(fields) <= 19 {
		return observation{present: true}
	}
	// Z: exited, and not reaped by its parent yet. X: dead.
	if fields[0] == "Z" || fields[0] == "X" {
		return observation{}
	}
	return observation{present: true, identity: "linux:" + fields[19]}
}
