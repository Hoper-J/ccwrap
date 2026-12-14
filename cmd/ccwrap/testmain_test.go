package main

import (
	"os"
	"testing"

	"github.com/Hoper-J/ccwrap/internal/app"
	"github.com/Hoper-J/ccwrap/internal/testutil"
)

// TestMain gives this test process a runtime dir of its own. Tests here build
// and start ccwrap, and a ccwrap sweeps the runtime dir it resolves on every
// launch: resolved from the developer's TMPDIR, that is the directory of the
// sessions running on the machine.
func TestMain(m *testing.M) {
	cleanup := testutil.IsolateRuntimeDir()
	code := m.Run()
	cleanup()
	os.Exit(code)
}

func TestTestProcessStaysOutOfTheDevelopersRuntimeDir(t *testing.T) {
	isolated, err := app.DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCWRAP_RUNTIME_DIR", "")
	developers, err := app.DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	if isolated.RuntimeDir == developers.RuntimeDir {
		t.Fatalf("tests in this package resolve the developer's runtime dir %s", developers.RuntimeDir)
	}
}
