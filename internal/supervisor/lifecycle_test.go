package supervisor

import (
	"os"
	"os/exec"
	"testing"

	"github.com/Hoper-J/ccwrap/internal/model"
	"github.com/Hoper-J/ccwrap/internal/procidentity"
)

// The supervisor ends a session when Claude Code's pid is gone or names
// another process now, and only then: a pid that still runs, and that it
// cannot tell to be another process, stays Claude Code.
func TestSessionEndsOnlyWhenClaudeCodeIsNoLongerThere(t *testing.T) {
	self, err := procidentity.Current()
	if err != nil {
		t.Fatal(err)
	}
	another, err := procidentity.Of(os.Getppid())
	if err != nil {
		t.Fatal(err)
	}
	// The test binary, asked to run no tests, exits at once.
	exited := exec.Command(os.Args[0], "-test.run=^$")
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		pid      int
		identity string
		ended    bool
	}{
		{"it is still Claude Code", os.Getpid(), self, false},
		{"nothing was recorded and the pid runs", os.Getpid(), "", false},
		{"an identity the supervisor cannot read", os.Getpid(), "ps:Thu Jan 1 00:00:00 1970", false},
		{"the pid was reused", os.Getpid(), another, true},
		{"the pid is gone", exited.Process.Pid, self, true},
		{"the pid is gone and nothing was recorded", exited.Process.Pid, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newTestSessionForCreate(t)
			id := srv.listSessions()[0].ID
			if err := srv.attachSession(id, model.SessionAttachRequest{ClaudePID: tc.pid, ClaudeIdentity: tc.identity}); err != nil {
				t.Fatal(err)
			}
			srv.updateSessionLifecycle()
			if ended := srv.listSessions()[0].State == model.StateEnded; ended != tc.ended {
				t.Fatalf("session ended = %v, want %v", ended, tc.ended)
			}
		})
	}
}
