package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hoper-J/ccwrap/internal/manifest"
	"github.com/Hoper-J/ccwrap/internal/model"
	"github.com/Hoper-J/ccwrap/internal/procidentity"
	"github.com/Hoper-J/ccwrap/internal/testutil"
)

// A running session's runtime, published the way the launcher publishes it,
// survives the startup sweep of a ccwrap whose environment is not the
// session's. The sweep is every launch's first act, so one ccwrap started
// under another timezone or locale (a live test's child, a command run inside
// a session with an injected TZ) once removed every running session's runtime
// dir: the sessions kept running, and nothing could find them.
func TestSweepSparesRuntimePublishedUnderAnotherEnvironment(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ob.sock")
	const id = "sess-observed"
	dir := paths.SessionDir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// writeManifest records the calling process as the supervisor: this test
	// process is the running session.
	sess := &model.Session{ID: id, CreatedAt: time.Now(), State: model.StateActive}
	if err := writeManifest(dir, filepath.Join(dir, "control.sock"), sess, model.EgressConfig{}); err != nil {
		t.Fatal(err)
	}
	// Two timezones, so that one differs from the publisher's wherever this
	// runs; likewise the locales.
	for _, env := range [][2]string{
		{"TZ", "America/Los_Angeles"}, {"TZ", "Asia/Shanghai"},
		{"LANG", "zh_CN.UTF-8"}, {"LANG", "C"}, {"LC_ALL", "fr_FR.UTF-8"},
	} {
		t.Setenv(env[0], env[1])
		sweepOrphanSessions(paths)
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("a sweep under %s=%s removed the running session's runtime: %v", env[0], env[1], err)
		}
	}
}

// The launcher publishes the supervisor's identity in a field only this
// version and later read, and leaves the start token of ccwrap up to 0.2.1
// out. Every one of those releases goes by the pid alone when the token is
// empty, and takes any token it cannot reproduce for a reused pid, whose
// runtime it then removes: a value there would hand every session of this
// version to the sweep of an older one.
func TestPublishedManifestLeavesTheLegacyStartTokenOut(t *testing.T) {
	dir := t.TempDir()
	sess := &model.Session{ID: "sess-published", CreatedAt: time.Now(), State: model.StateActive}
	if err := writeManifest(dir, filepath.Join(dir, "control.sock"), sess, model.EgressConfig{}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(manifest.Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if token, ok := fields["supervisor_start_token"]; ok {
		t.Fatalf("the manifest carries supervisor_start_token %s", token)
	}
	want, err := procidentity.Current()
	if err != nil {
		t.Fatal(err)
	}
	var got string
	if err := json.Unmarshal(fields["supervisor_identity"], &got); err != nil || got != want {
		t.Fatalf("supervisor_identity = %s (%v), want %q", fields["supervisor_identity"], err, want)
	}
}
