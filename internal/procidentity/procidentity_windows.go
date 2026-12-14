package procidentity

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

// platformObserve reads pid's creation time. Windows reuses process ids
// soon, but never with the same creation time.
func platformObserve(pid int) observation {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		// Another user's process can refuse to be opened; it still runs.
		return observation{present: errors.Is(err, windows.ERROR_ACCESS_DENIED)}
	}
	defer windows.CloseHandle(h)
	// A process that exited stays open while anyone holds a handle to it.
	if ev, err := windows.WaitForSingleObject(h, 0); err != nil || ev != uint32(windows.WAIT_TIMEOUT) {
		return observation{}
	}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return observation{present: true}
	}
	return observation{present: true, identity: fmt.Sprintf("windows:%d", uint64(created.HighDateTime)<<32|uint64(created.LowDateTime))}
}

// legacyStartToken: no ccwrap for Windows ever recorded ps text.
func legacyStartToken(int) (string, bool) {
	return "", false
}
