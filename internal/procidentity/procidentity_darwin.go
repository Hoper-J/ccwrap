package procidentity

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// zombie is SZOMB in <sys/proc.h>: exited, and not reaped by its parent yet.
const zombie = 5

// platformObserve reads the start time the kernel recorded for pid. It takes
// one sysctl and no environment, where the `ps` it replaces forked on every
// call and formatted the time for the caller's locale and timezone.
func platformObserve(pid int) observation {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid {
		// No such process, or a process table this one may not read.
		return observation{present: pidPresent(pid)}
	}
	if kp.Proc.P_stat == zombie {
		return observation{}
	}
	start := kp.Proc.P_starttime
	return observation{present: true, identity: fmt.Sprintf("darwin:%d.%06d", start.Sec, start.Usec)}
}
