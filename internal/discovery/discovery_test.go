package discovery

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hoper-J/ccwrap/internal/app"
	"github.com/Hoper-J/ccwrap/internal/manifest"
	"github.com/Hoper-J/ccwrap/internal/model"
	"github.com/Hoper-J/ccwrap/internal/procidentity"
	"github.com/Hoper-J/ccwrap/internal/testutil"
)

// legacyToken is a start token of a ccwrap up to 0.2.1 whose text this
// process does not reproduce: it followed the recorder's locale and timezone.
const legacyToken = "ps:Thu Jan 1 00:00:00 1970"

// What a test puts at the control socket a manifest names.
const (
	answers        = "answers as this session"
	answersAsOther = "answers as another session"
	answersForPath = "answers for another socket path"
	silent         = "is there, and nobody answers"
	mute           = "takes the question, and never answers it"
	missing        = "is not there"
	unnamed        = "is not named in the manifest"
)

// exitedPID is the pid of a process that has ended: the test binary, asked
// to run no tests, exits at once. It is not reaped until the test is over, so
// that no other process can take the pid meanwhile.
func exitedPID(t *testing.T) int {
	t.Helper()
	exited := exec.Command(os.Args[0], "-test.run=^$")
	if err := exited.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exited.Wait() })
	for deadline := time.Now().Add(30 * time.Second); procidentity.Check(exited.Process.Pid, "") != procidentity.Gone; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the helper process did not exit")
		}
	}
	return exited.Process.Pid
}

func identityOf(t *testing.T, pid int) string {
	t.Helper()
	identity, err := procidentity.Of(pid)
	if err != nil {
		t.Fatal(err)
	}
	return identity
}

// publish writes the manifest of session id under paths, with supervisor pid
// and whatever record adds, and puts socket at its control socket. It returns
// the session's runtime dir and how many times the socket was asked.
func publish(t *testing.T, paths app.Paths, id string, pid int, socket string, record func(*model.SessionManifest)) (dir string, asked *atomic.Int32) {
	t.Helper()
	sp := paths.SessionPaths(id)
	if err := os.MkdirAll(sp.RuntimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := model.SessionManifest{
		SessionID:     id,
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
		State:         model.StateActive,
		SupervisorPID: pid,
		ControlSocket: sp.SocketPath,
	}
	asked = &atomic.Int32{}
	status := model.StatusResponse{SessionID: id, SocketPath: sp.SocketPath}
	switch socket {
	case answers:
	case answersAsOther:
		status.SessionID = "sess-somebody-else"
	case answersForPath:
		status.SocketPath = filepath.Join(sp.RuntimeDir, "elsewhere.sock")
	case silent:
		if err := os.WriteFile(sp.SocketPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	case mute, missing:
	case unnamed:
		m.ControlSocket = ""
	default:
		t.Fatalf("unknown socket fixture %q", socket)
	}
	if strings.HasPrefix(socket, "answers") || socket == mute {
		ln, err := net.Listen("unix", sp.SocketPath)
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
			asked.Add(1)
			if socket == mute {
				<-r.Context().Done() // until the asker gives up
				return
			}
			_ = json.NewEncoder(w).Encode(status)
		})
		srv := &http.Server{Handler: mux}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() { _ = srv.Close() })
	}
	if record != nil {
		record(&m)
	}
	if err := manifest.Write(manifest.Path(sp.RuntimeDir), m); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return sp.RuntimeDir, asked
}

func scanOne(t *testing.T, paths app.Paths) Session {
	t.Helper()
	sessions, err := Scan(paths)
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("Scan() sessions = %d, want 1", len(sessions))
	}
	return sessions[0]
}

// One classification per session, from what can be observed about it: its
// manifest, whether its supervisor's pid is still the recorded process, and
// what answers at its control socket.
//
// A session whose control socket answers as that session is active, whatever
// else is unknown: its own answer says it runs, even to an observer whose
// process table does not hold its supervisor (a container, a guest system),
// or reads it differently. Short of that answer, only a supervisor the
// process table says has ended (its pid is gone, or names another process
// now) makes a session reclaimable. Everything in between is a session that
// can be neither used nor removed, with the reason why.
func TestScanClassifiesEachSession(t *testing.T) {
	self := os.Getpid()
	exited := exitedPID(t)
	mine := identityOf(t, self)
	another := identityOf(t, os.Getppid())
	identity := func(v string) func(*model.SessionManifest) {
		return func(m *model.SessionManifest) { m.SupervisorIdentity = v }
	}
	token := func(m *model.SessionManifest) { m.SupervisorStartToken = legacyToken }
	nothing := func(*model.SessionManifest) {}

	for _, tc := range []struct {
		name   string
		pid    int
		record func(*model.SessionManifest)
		socket string
		want   State
		reason string // a part of Reason; "" for no reason at all
	}{
		{"its supervisor runs and answers", self, identity(mine), answers, Active, ""},
		{"it answers, and its legacy start token reads differently here", self, token, answers, Active, ""},
		{"it answers, and nothing was recorded for its supervisor", self, nothing, answers, Active, ""},
		{"it answers, and no process here has its supervisor's pid", exited, identity(mine), answers, Active, ""},
		{"it answers, and its supervisor's pid is another process here", self, identity(another), answers, Active, ""},
		{"it answers, and its manifest names no supervisor", 0, nothing, answers, Active, ""},

		{"its supervisor exited", exited, identity(mine), missing, Reclaimable, "not running"},
		{"its supervisor exited, a legacy start token recorded", exited, token, missing, Reclaimable, "not running"},
		{"its supervisor exited, nothing recorded", exited, nothing, missing, Reclaimable, "not running"},
		{"its supervisor exited and left its socket file", exited, identity(mine), silent, Reclaimable, "not running"},
		{"its supervisor exited, another session answers on its socket", exited, identity(mine), answersAsOther, Reclaimable, "not running"},
		{"its supervisor's pid names another process, nobody answers", self, identity(another), silent, Reclaimable, "another process"},

		{"its supervisor runs, nobody answers", self, identity(mine), silent, ControlUnavailable, "did not answer"},
		{"its supervisor runs, the question is never answered", self, identity(mine), mute, ControlUnavailable, "did not answer within 700ms"},
		{"its supervisor runs, another session answers", self, identity(mine), answersAsOther, ControlUnavailable, "sess-somebody-else"},
		{"its supervisor runs, the answer is for another socket", self, identity(mine), answersForPath, ControlUnavailable, "another path"},

		{"its supervisor runs, the control socket is gone", self, identity(mine), missing, RuntimeMetadataMissing, "control socket"},
		{"its supervisor runs, the manifest names no control socket", self, identity(mine), unnamed, RuntimeMetadataMissing, "control socket"},
		{"the manifest names no supervisor, nobody answers", 0, nothing, silent, RuntimeMetadataMissing, "supervisor pid"},

		{"a legacy start token reads differently here, nobody answers", self, token, silent, IdentityUncertain, "did not answer"},
		{"a legacy start token reads differently here, the control socket is gone", self, token, missing, IdentityUncertain, "control socket"},
		{"nothing recorded, another session answers", self, nothing, answersAsOther, IdentityUncertain, "sess-somebody-else"},
		{"a record in a form this version does not know, nobody answers", self, identity("definitely-not-the-current-process"), silent, IdentityUncertain, "did not answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := testutil.ShortAppPaths(t, "d.sock")
			publish(t, paths, "sess-one", tc.pid, tc.socket, tc.record)
			ds := scanOne(t, paths)
			if ds.State != tc.want {
				t.Fatalf("State = %q (%s), want %q", ds.State, ds.Reason, tc.want)
			}
			if tc.reason == "" && ds.Reason != "" {
				t.Fatalf("Reason = %q, want none", ds.Reason)
			}
			if !strings.Contains(ds.Reason, tc.reason) {
				t.Fatalf("Reason = %q, want it to mention %q", ds.Reason, tc.reason)
			}
			// The reason is for a person: the placeholder URL a request to a
			// unix socket carries tells them nothing.
			if strings.Contains(ds.Reason, "http://") {
				t.Fatalf("Reason = %q carries the request's placeholder URL", ds.Reason)
			}
			if ds.Manifest.SessionID != "sess-one" {
				t.Fatalf("session id = %q", ds.Manifest.SessionID)
			}
		})
	}
}

// A manifest that does not say which session it is, says another one, or
// cannot be read tells nothing about who owns the directory it lies in: the
// session is listed under the directory's name with its metadata missing,
// even when the pid in it has exited.
func TestScanListsADamagedManifestUnderItsDirectory(t *testing.T) {
	exited := exitedPID(t)
	for name, damage := range map[string]struct {
		record func(*model.SessionManifest)
		raw    string
		reason string
	}{
		"no session id":      {record: func(m *model.SessionManifest) { m.SessionID = "" }, reason: "no session id"},
		"another session id": {record: func(m *model.SessionManifest) { m.SessionID = "sess-other" }, reason: `"sess-other" does not match directory "sess-dir"`},
		"not JSON":           {raw: "{ truncated", reason: "manifest unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			paths := testutil.ShortAppPaths(t, "d.sock")
			dir, _ := publish(t, paths, "sess-dir", exited, missing, damage.record)
			if damage.raw != "" {
				if err := os.WriteFile(manifest.Path(dir), []byte(damage.raw), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ds := scanOne(t, paths)
			if ds.State != RuntimeMetadataMissing || !strings.Contains(ds.Reason, damage.reason) {
				t.Fatalf("Scan() = %q, %q; want %q mentioning %q", ds.State, ds.Reason, RuntimeMetadataMissing, damage.reason)
			}
			if ds.Manifest.SessionID != "sess-dir" {
				t.Fatalf("session id = %q, want the directory's name", ds.Manifest.SessionID)
			}
		})
	}
}

// A session directory without a manifest file is not a published session: a
// launch makes the directory before it publishes the manifest, so a scan
// during a launch finds exactly that.
func TestScanSkipsADirectoryWithoutAManifest(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "d.sock")
	if err := os.MkdirAll(paths.SessionDir("sess-starting"), 0o700); err != nil {
		t.Fatal(err)
	}
	sessions, err := Scan(paths)
	if err != nil || len(sessions) != 0 {
		t.Fatalf("Scan() = %v, %v; want no sessions", sessions, err)
	}
}

// Another user who can write to the runtime dir could plant manifests that
// point ccwrap at their own sockets; Scan refuses the dir instead.
func TestScanRefusesRuntimeDirOthersCanWrite(t *testing.T) {
	tmp := t.TempDir()
	paths := app.Paths{RuntimeDir: filepath.Join(tmp, "run"), StateDir: filepath.Join(tmp, "state")}
	if err := os.MkdirAll(paths.SessionsDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	testutil.MakeWritableByOthers(t, paths.RuntimeDir)
	if _, err := Scan(paths); err == nil || !strings.Contains(err.Error(), "refusing runtime directory") {
		t.Fatalf("Scan() error = %v, want a refusal", err)
	}
	if _, err := Find(paths, "any"); err == nil || !strings.Contains(err.Error(), "refusing runtime directory") {
		t.Fatalf("Find() error = %v, want a refusal", err)
	}
}

// Match takes a session's full ID or a prefix of exactly one session's ID,
// so the 8-character IDs ccwrap prints can name a session.
func TestMatch(t *testing.T) {
	var sessions []Session
	for _, id := range []string{"46613c6d8343c8ec", "4661aaaa00000000", "c24c23b73cf888f9", "beef", "beef0001"} {
		sessions = append(sessions, Session{Manifest: model.SessionManifest{SessionID: id}})
	}
	for _, tc := range []struct{ id, want string }{
		{"46613c6d8343c8ec", "46613c6d8343c8ec"},
		{"46613c6d", "46613c6d8343c8ec"},
		{"c", "c24c23b73cf888f9"},
		{"beef", "beef"}, // a full ID wins over the IDs it begins
		{"4661", `!"4661" matches several sessions (46613c6d8343c8ec, 4661aaaa00000000)`},
		{"zz", "!session zz not found"},
		{"", "!no session ID given"},
	} {
		got, err := Match(sessions, tc.id)
		if want, ok := strings.CutPrefix(tc.want, "!"); ok {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("Match(%q) = %v, %v; want error %q", tc.id, got, err, want)
			}
			continue
		}
		if err != nil || got.Manifest.SessionID != tc.want {
			t.Errorf("Match(%q) = %v, %v; want %s", tc.id, got, err, tc.want)
		}
	}
}

// Cleanup removes the runtime of a session whose supervisor has ended, with
// everything in it, and of no other: not a session that answers, and not one
// whose end it cannot prove, whether its supervisor is silent, cannot be told
// apart, or is named by a manifest that is damaged.
func TestCleanupRemovesOnlyReclaimableSessions(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "d.sock")
	self := os.Getpid()
	exited := exitedPID(t)
	mine := func(m *model.SessionManifest) { m.SupervisorIdentity = identityOf(t, self) }

	deadDir, _ := publish(t, paths, "sess-dead", exited, missing, mine)
	deadBodies := filepath.Join(deadDir, "bodies")
	if err := os.MkdirAll(deadBodies, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deadBodies, "x.json"), []byte(`{"body":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	kept := map[string]string{}
	kept["sess-live"], _ = publish(t, paths, "sess-live", self, answers, mine)
	// Its supervisor's pid is in no process table this observer can read,
	// and the session answers for itself: it runs somewhere this one cannot see.
	kept["sess-elsewhere"], _ = publish(t, paths, "sess-elsewhere", exited, answers, mine)
	kept["sess-silent"], _ = publish(t, paths, "sess-silent", self, silent, mine)
	kept["sess-uncertain"], _ = publish(t, paths, "sess-uncertain", self, missing, func(m *model.SessionManifest) { m.SupervisorStartToken = legacyToken })
	kept["sess-unknown-form"], _ = publish(t, paths, "sess-unknown-form", self, missing, func(m *model.SessionManifest) { m.SupervisorIdentity = "definitely-not-the-current-process" })
	kept["sess-no-socket"], _ = publish(t, paths, "sess-no-socket", self, missing, mine)
	kept["sess-no-pid"], _ = publish(t, paths, "sess-no-pid", 0, missing, nil)
	kept["sess-no-id"], _ = publish(t, paths, "sess-no-id", exited, missing, func(m *model.SessionManifest) { m.SessionID = "" })
	kept["sess-wrong-id"], _ = publish(t, paths, "sess-wrong-id", exited, missing, func(m *model.SessionManifest) { m.SessionID = "sess-dead" })
	kept["sess-garbled"], _ = publish(t, paths, "sess-garbled", exited, missing, nil)
	if err := os.WriteFile(manifest.Path(kept["sess-garbled"]), []byte("{ truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	liveBody := filepath.Join(kept["sess-live"], "bodies", "y.json")
	if err := os.MkdirAll(filepath.Dir(liveBody), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(liveBody, []byte(`{"body":2}`), 0o600); err != nil {
		t.Fatal(err)
	}

	removed, err := Cleanup(paths)
	if err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}
	if len(removed) != 1 || removed[0] != "sess-dead" {
		t.Fatalf("Cleanup() removed = %#v, want [sess-dead]", removed)
	}
	if _, err := os.Stat(deadDir); !os.IsNotExist(err) {
		t.Fatalf("the ended session's runtime must be removed with its bodies, stat err = %v", err)
	}
	for id, dir := range kept {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s: its runtime was removed: %v", id, err)
		}
	}
	if _, err := os.Stat(liveBody); err != nil {
		t.Fatalf("the live session's body file must be untouched: %v", err)
	}
}

// ccwrap status --json keeps the two fields scripts already read, derived
// from the classification, next to the classification itself.
func TestSessionJSONKeepsReachableAndStale(t *testing.T) {
	for _, tc := range []struct {
		session          Session
		reachable, stale bool
	}{
		{Session{State: Active}, true, false},
		{Session{State: Reclaimable, Reason: "supervisor not running"}, false, true},
		{Session{State: ControlUnavailable, Reason: "control socket did not answer"}, false, false},
		{Session{State: IdentityUncertain, Reason: "r"}, false, false},
		{Session{State: RuntimeMetadataMissing, Reason: "r"}, false, false},
	} {
		tc.session.Manifest.SessionID = "sess-json"
		raw, err := json.Marshal(tc.session)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Manifest  model.SessionManifest `json:"manifest"`
			State     string                `json:"state"`
			Reason    string                `json:"reason"`
			Reachable *bool                 `json:"reachable"`
			Stale     *bool                 `json:"stale"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.Reachable == nil || got.Stale == nil {
			t.Fatalf("%s: reachable and stale must both be present: %s", tc.session.State, raw)
		}
		if got.State != string(tc.session.State) || got.Reason != tc.session.Reason || *got.Reachable != tc.reachable || *got.Stale != tc.stale || got.Manifest.SessionID != "sess-json" {
			t.Errorf("%s: JSON = %s", tc.session.State, raw)
		}
	}
}

// What the status line and the dashboard header count: the sessions that
// answer, the ones that can be neither used nor removed, and what ended
// sessions left behind.
func TestCountGroupsSessionsTheWayTheyAreShown(t *testing.T) {
	var sessions []Session
	for _, s := range []State{Active, Active, ControlUnavailable, IdentityUncertain, RuntimeMetadataMissing, Reclaimable} {
		sessions = append(sessions, Session{State: s})
	}
	tally := Count(sessions)
	if tally != (Tally{Active: 2, Unreachable: 3, Leftover: 1}) {
		t.Fatalf("Count() = %+v", tally)
	}
	if got := tally.String(); got != "2 active · 3 unreachable · 1 leftover" {
		t.Fatalf("Tally = %q", got)
	}
	for state, want := range map[State]string{
		Active: "active", Reclaimable: "leftover",
		ControlUnavailable: "unreachable", IdentityUncertain: "unreachable", RuntimeMetadataMissing: "unreachable",
	} {
		if got := state.Label(); got != want {
			t.Errorf("%q is shown as %q, want %q", state, got, want)
		}
	}
}

// Recheck looks at an active session again, for a caller about to do
// something to it: the scan that called it active is a moment old. It goes
// by the manifest it was given, and by the process table and the control
// socket as they are now.
func TestRecheckLooksAgainAtAnActiveSession(t *testing.T) {
	self := os.Getpid()
	mine := identityOf(t, self)
	another := identityOf(t, os.Getppid())
	for _, tc := range []struct {
		name     string
		identity string
		socket   string
		want     State
	}{
		{"still answering", mine, answers, Active},
		{"nobody answers any more, and its supervisor's pid names another process", another, silent, Reclaimable},
		{"its control socket is gone", mine, missing, RuntimeMetadataMissing},
		{"nobody answers any more", mine, silent, ControlUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := testutil.ShortAppPaths(t, "d.sock")
			dir, _ := publish(t, paths, "sess-one", self, tc.socket, func(m *model.SessionManifest) { m.SupervisorIdentity = tc.identity })
			found := scanOne(t, paths)
			found.State, found.Reason = Active, "" // what an earlier scan said
			// The manifest in hand is what it goes by: the file is not read again.
			if err := os.Remove(manifest.Path(dir)); err != nil {
				t.Fatal(err)
			}
			if got := Recheck(found); got.State != tc.want {
				t.Fatalf("Recheck() = %q (%s), want %q", got.State, got.Reason, tc.want)
			}
		})
	}
	// A session that was not active has nothing to confirm.
	left := Session{State: Reclaimable, Reason: "supervisor pid 4242 is not running", Manifest: model.SessionManifest{SessionID: "sess-left"}}
	if got := Recheck(left); got != left {
		t.Fatalf("Recheck() changed a session that was not active: %+v", got)
	}
}

// Err says why a session cannot be asked or told anything: it has ended, or
// it is not answering.
func TestSessionErr(t *testing.T) {
	m := model.SessionManifest{SessionID: "sess-one"}
	for _, tc := range []struct {
		session Session
		want    string
	}{
		{Session{Manifest: m, State: Active}, ""},
		{Session{Manifest: m, State: Reclaimable, Reason: "supervisor pid 4242 is not running"}, "session sess-one has ended: supervisor pid 4242 is not running"},
		{Session{Manifest: m, State: ControlUnavailable, Reason: "control socket did not answer"}, "session sess-one is not answering: control socket did not answer"},
		{Session{Manifest: m, State: IdentityUncertain, Reason: "r"}, "session sess-one is not answering: r"},
		{Session{Manifest: m, State: RuntimeMetadataMissing, Reason: "r"}, "session sess-one is not answering: r"},
		{Session{Manifest: m}, "session sess-one is not answering"},
	} {
		err := tc.session.Err()
		if (err == nil) != (tc.want == "") || (err != nil && err.Error() != tc.want) {
			t.Errorf("%q: Err() = %v, want %q", tc.session.State, err, tc.want)
		}
	}
}

// Find classifies the one session it is asked for, by its ID or the start of
// it, and asks no other session's supervisor anything.
func TestFindAsksOnlyTheSessionItNames(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "d.sock")
	mine := func(m *model.SessionManifest) { m.SupervisorIdentity = identityOf(t, os.Getpid()) }
	_, askedA := publish(t, paths, "aaaa1111", os.Getpid(), answers, mine)
	_, askedB := publish(t, paths, "bbbb2222", os.Getpid(), answers, mine)
	publish(t, paths, "bbbb3333", exitedPID(t), missing, mine)
	// A directory without a manifest is no more a session to Find than to Scan.
	if err := os.MkdirAll(paths.SessionDir("dddd4444"), 0o700); err != nil {
		t.Fatal(err)
	}

	ds, err := Find(paths, "aaaa")
	if err != nil {
		t.Fatalf("Find() error = %v", err)
	}
	if ds.Manifest.SessionID != "aaaa1111" || ds.State != Active {
		t.Fatalf("Find() = %s, %q; want aaaa1111, active", ds.Manifest.SessionID, ds.State)
	}
	if askedA.Load() != 1 || askedB.Load() != 0 {
		t.Fatalf("asked aaaa1111 %d times and bbbb2222 %d times; want 1 and 0", askedA.Load(), askedB.Load())
	}
	if ds, err := Find(paths, "bbbb3333"); err != nil || ds.State != Reclaimable {
		t.Fatalf("Find(an ended session) = %+v, %v; want it found, reclaimable", ds, err)
	}
	for id, want := range map[string]string{
		"cccc": "session cccc not found",
		"dddd": "session dddd not found",
		"bbbb": `"bbbb" matches several sessions (bbbb2222, bbbb3333)`,
		"":     "no session ID given",
	} {
		if _, err := Find(paths, id); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Find(%q) error = %v, want %q", id, err, want)
		}
	}
	if askedB.Load() != 0 {
		t.Fatalf("bbbb2222 was asked %d times by lookups that did not name it", askedB.Load())
	}
}

// supervisorAt serves handlers on a control socket and returns its path.
func supervisorAt(t *testing.T, handlers map[string]http.HandlerFunc) string {
	t.Helper()
	sock := testutil.ShortAppPaths(t, "a.sock").SocketPath
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for pattern, handler := range handlers {
		mux.HandleFunc(pattern, handler)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

// Ask gets a session's state from its supervisor.
func TestAskReturnsWhatTheSupervisorSays(t *testing.T) {
	active := func(sock string) Session {
		return Session{State: Active, Manifest: model.SessionManifest{SessionID: "sess-one", ControlSocket: sock}}
	}

	sock := supervisorAt(t, map[string]http.HandlerFunc{
		"GET /v1/sessions/sess-one": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(model.Session{ID: "sess-one", ProjectDir: "/work/app"})
		},
	})
	sess, err := Ask(context.Background(), active(sock))
	if err != nil || sess.ID != "sess-one" || sess.ProjectDir != "/work/app" {
		t.Fatalf("Ask() = %+v, %v", sess, err)
	}

	// A supervisor that does not know the session by this ID is asked for
	// the session it has.
	sock = supervisorAt(t, map[string]http.HandlerFunc{
		"GET /v1/sessions": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(model.SessionsResponse{Sessions: []model.Session{{ID: "sess-own-name", ProjectDir: "/work/app"}}})
		},
	})
	sess, err = Ask(context.Background(), active(sock))
	if err != nil || sess.ID != "sess-own-name" {
		t.Fatalf("Ask() of a supervisor that lists its session = %+v, %v", sess, err)
	}

	// The caller's deadline bounds the wait for a supervisor that is slow.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	sock = supervisorAt(t, map[string]http.HandlerFunc{
		"/": func(w http.ResponseWriter, r *http.Request) { <-release },
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	began := time.Now()
	if sess, err := Ask(ctx, active(sock)); err == nil {
		t.Fatalf("Ask() of a supervisor that never answers = %+v", sess)
	}
	if waited := time.Since(began); waited > time.Second {
		t.Fatalf("Ask() waited %v past a 50ms deadline", waited)
	}
}

// A session that is not active is not asked: Ask says why instead.
func TestAskLeavesASessionThatIsNotActiveAlone(t *testing.T) {
	var asked atomic.Int32
	sock := supervisorAt(t, map[string]http.HandlerFunc{
		"/": func(w http.ResponseWriter, r *http.Request) { asked.Add(1) },
	})
	silent := Session{
		State: ControlUnavailable, Reason: "control socket did not answer",
		Manifest: model.SessionManifest{SessionID: "sess-one", ControlSocket: sock},
	}
	sess, err := Ask(context.Background(), silent)
	if sess != nil || err == nil || err.Error() != "session sess-one is not answering: control socket did not answer" {
		t.Fatalf("Ask() = %+v, %v", sess, err)
	}
	if asked.Load() != 0 {
		t.Fatalf("the supervisor was asked %d times", asked.Load())
	}
}
