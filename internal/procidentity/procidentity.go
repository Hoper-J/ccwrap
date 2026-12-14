// Package procidentity tells whether a pid is still the process it was when
// its identity was recorded.
//
// A process's identity is its pid together with the start time its kernel
// recorded for it: a fact about the process, the same for whoever asks and
// under whatever locale or timezone they ask. A session records its
// supervisor's identity in the manifest, and every later observer of that
// session (another launch's sweep, ccwrap ui, ccwrap stop) checks the pid
// against it.
package procidentity

import (
	"fmt"
	"os"
	"strings"
)

// Verdict is what an observer can say about a pid and a recorded identity.
type Verdict int

const (
	// Uncertain: a process has the pid, and whether it is the recorded one
	// cannot be told. It is never evidence that the recorded process ended.
	Uncertain Verdict = iota
	// Same: the pid is still the recorded process.
	Same
	// Different: the recorded process ended, and the pid now names another.
	Different
	// Gone: no running process has the pid.
	Gone
)

func (v Verdict) String() string {
	switch v {
	case Same:
		return "same process"
	case Different:
		return "different process"
	case Gone:
		return "gone"
	}
	return "uncertain"
}

// legacyPrefix marks the start token ccwrap up to 0.2.1 recorded on macOS:
// the text `ps -o lstart=` printed, in the locale and timezone of whichever
// process asked. Two observers in different environments got different text
// for one process, so such a token can confirm a process and never refute it.
const legacyPrefix = "ps:"

// observation is what the platform's process table says about one pid.
type observation struct {
	// present: a process that has not exited holds the pid.
	present bool
	// identity of that process, or "" when the table would not say.
	identity string
}

// observe looks a pid up in the platform's process table. It is a variable
// so that this package's tests can stand in for a table that will not answer.
var observe = platformObserve

// Of returns the identity of the running process pid, for recording.
func Of(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d", pid)
	}
	o := observe(pid)
	if !o.present {
		return "", fmt.Errorf("process %d is not running", pid)
	}
	if o.identity == "" {
		return "", fmt.Errorf("process %d: identity unavailable", pid)
	}
	return o.identity, nil
}

// Current returns this process's identity.
func Current() (string, error) {
	return Of(os.Getpid())
}

// Check reports whether pid is still the process whose identity was recorded.
// Gone needs only the pid; Different needs two identities of the same kind.
// With nothing recorded, with an identity it cannot read or compare, and with
// a legacy start token whose text differs, a present pid is Uncertain.
func Check(pid int, recorded string) Verdict {
	if pid <= 0 {
		return Gone
	}
	o := observe(pid)
	if !o.present {
		return Gone
	}
	recorded = strings.TrimSpace(recorded)
	if strings.HasPrefix(recorded, legacyPrefix) {
		if now, ok := legacyStartToken(pid); ok && now == recorded {
			return Same
		}
		return Uncertain
	}
	if recorded == "" || o.identity == "" || kind(recorded) != kind(o.identity) {
		return Uncertain
	}
	if recorded == o.identity {
		return Same
	}
	return Different
}

// kind is the part of an identity that names how it was taken ("darwin",
// "linux", "windows"); identities of different kinds do not compare.
func kind(identity string) string {
	k, _, ok := strings.Cut(identity, ":")
	if !ok {
		return ""
	}
	return k
}
