//go:build !windows

package procidentity

import (
	"os"
	"os/exec"
	"runtime"
	"testing"
)

// The start token of ccwrap up to 0.2.1 is ps text in the recording
// process's timezone and locale. Read back in the same environment it
// confirms the process; read back in another it proves nothing, where it
// used to "prove" the pid had been reused.
func TestLegacyStartTokenConfirmsAndNeverRefutes(t *testing.T) {
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip("no ps")
	}
	t.Setenv("LC_ALL", "C")
	t.Setenv("TZ", "UTC")
	token, ok := legacyStartToken(os.Getpid())
	if !ok {
		// Only macOS releases recorded such tokens; elsewhere a ps without
		// lstart (busybox) just has none to read.
		if runtime.GOOS == "darwin" {
			t.Fatal("no legacy start token for this process")
		}
		t.Skip("this system's ps prints no lstart")
	}
	check(t, os.Getpid(), token, Same)

	t.Setenv("TZ", "America/Los_Angeles")
	if elsewhere, _ := legacyStartToken(os.Getpid()); elsewhere == token {
		t.Skip("this system prints both timezones alike (no zoneinfo?)")
	}
	check(t, os.Getpid(), token, Uncertain)

	// However the text reads, a pid nobody holds is gone.
	check(t, exited(t), token, Gone)
}
