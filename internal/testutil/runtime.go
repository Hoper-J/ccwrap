package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

const (
	runtimeDirEnv = "CCWRAP_RUNTIME_DIR"
	// isolatedEnv marks a test process whose runtime dir an ancestor test
	// process already isolated, so that a helper process the test binary
	// starts of itself keeps that dir instead of making one of its own.
	isolatedEnv = "CCWRAP_TEST_RUNTIME_ISOLATED"
)

// HermeticRuntimeEnv returns the environment entry that gives a ccwrap a test
// starts a runtime dir of its own. Without it that ccwrap resolves the
// developer's runtime dir from TMPDIR: its startup sweep then judges the
// sessions running on the machine, and its own session lands among them.
// Every harness that builds the environment of a ccwrap process adds it. The
// dir is private and short enough for a session's control socket.
func HermeticRuntimeEnv(t testing.TB) string {
	t.Helper()
	return runtimeDirEnv + "=" + filepath.Join(shortTempDir(t, "ccwrap-t-"), "r")
}

// IsolateRuntimeDir points this test process, and whatever it starts with its
// own environment, at a runtime dir of its own, and returns the cleanup. It
// is for the TestMain of a package whose tests start ccwrap, as the default
// under HermeticRuntimeEnv: a harness that passes the process environment on
// stays out of the developer's runtime dir even when it forgets to ask.
func IsolateRuntimeDir() (cleanup func()) {
	if os.Getenv(isolatedEnv) != "" && os.Getenv(runtimeDirEnv) != "" {
		return func() {}
	}
	root, err := os.MkdirTemp(shortTempBase(), "ccwrap-t-")
	if err != nil {
		panic(fmt.Sprintf("testutil: isolate the runtime dir: %v", err))
	}
	_ = os.Setenv(runtimeDirEnv, filepath.Join(root, "r"))
	_ = os.Setenv(isolatedEnv, "1")
	return func() { _ = os.RemoveAll(root) }
}
