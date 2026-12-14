package uiservice

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Hoper-J/ccwrap/internal/app"
	"github.com/Hoper-J/ccwrap/internal/control"
	"github.com/Hoper-J/ccwrap/internal/manifest"
	"github.com/Hoper-J/ccwrap/internal/model"
	"github.com/Hoper-J/ccwrap/internal/procidentity"
	"github.com/Hoper-J/ccwrap/internal/profiles"
	"github.com/Hoper-J/ccwrap/internal/profiletest"
	"github.com/Hoper-J/ccwrap/internal/projects"
	"github.com/Hoper-J/ccwrap/internal/supervisor"
	"github.com/Hoper-J/ccwrap/internal/termlaunch"
	"github.com/Hoper-J/ccwrap/internal/testutil"
)

type running struct {
	srv  *Server
	info Info
	done chan struct{} // closed when Serve returns
}

func startUI(t *testing.T, paths app.Paths, env map[string]string, idle time.Duration) *running {
	t.Helper()
	srv := New(Options{
		Paths: paths, Version: "test", Exe: "/usr/local/bin/ccwrap",
		Getenv:      func(k string) string { return env[k] },
		Logger:      log.New(io.Discard, "", 0),
		IdleTimeout: idle, PollInterval: 30 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var serveErr error
	go func() { serveErr = srv.Serve(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("serve did not return")
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if info, ok := Running(context.Background(), paths); ok {
			return &running{srv: srv, info: info, done: done}
		}
		select {
		case <-done:
			t.Fatalf("serve exited: %v", serveErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("ui service did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *running) http(t *testing.T, method, path, body string, header map[string]string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, r.info.URL()+strings.TrimPrefix(path, "/"), strings.NewReader(body))
	for k, v := range header {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (r *running) write(t *testing.T, method, path, body string) (int, map[string]any) {
	return r.http(t, method, path, body, map[string]string{"X-CCWRAP-Token": r.srv.token})
}

func code(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

// One instance per user: a second Serve refuses, Stop ends the first and
// removes its files.
func TestLifecycle(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	r := startUI(t, paths, nil, time.Hour)
	if r.info.Version != "test" || r.info.PID != os.Getpid() || !strings.HasPrefix(r.info.HTTPAddr, "127.0.0.1:") {
		t.Fatalf("info = %+v", r.info)
	}
	second := New(Options{Paths: paths, Logger: log.New(io.Discard, "", 0)})
	if err := second.Serve(context.Background()); !errors.Is(err, ErrRunning) {
		t.Fatalf("second serve: %v", err)
	}
	if stopped, err := Stop(context.Background(), paths, 3*time.Second); !stopped || err != nil {
		t.Fatalf("stop: %v %v", stopped, err)
	}
	select {
	case <-r.done:
	case <-time.After(3 * time.Second):
		t.Fatal("serve did not return")
	}
	for _, f := range []string{infoFile, sockFile} {
		if _, err := os.Stat(filepath.Join(Dir(paths), f)); !os.IsNotExist(err) {
			t.Errorf("%s left behind", f)
		}
	}
	if _, ok := Running(context.Background(), paths); ok {
		t.Fatal("still running")
	}
}

// The port of the last run is reused; CCWRAP_UI_PORT fixes it, and a busy
// fixed port falls back with a note.
func TestPortChoice(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	r := startUI(t, paths, nil, time.Hour)
	first := r.info.HTTPAddr
	if _, err := Stop(context.Background(), paths, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	<-r.done
	if again := startUI(t, paths, nil, time.Hour); again.info.HTTPAddr != first {
		t.Fatalf("port not reused: %s then %s", first, again.info.HTTPAddr)
	}
	if _, err := Stop(context.Background(), paths, 3*time.Second); err != nil {
		t.Fatal(err)
	}

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := strconv.Itoa(busy.Addr().(*net.TCPAddr).Port)
	fixed := startUI(t, paths, map[string]string{PortEnv: port}, time.Hour)
	if strings.HasSuffix(fixed.info.HTTPAddr, ":"+port) || !strings.Contains(fixed.info.PortNote, port) {
		t.Fatalf("busy fixed port: %+v", fixed.info)
	}
}

// Browser-facing checks: unknown Hosts are refused; writes need the page's
// token and a same-site request.
func TestHTTPGuards(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	r := startUI(t, paths, nil, time.Hour)
	if status, _ := r.http(t, "GET", "/api/v1/meta", "", map[string]string{"Host": "evil.example"}); status != http.StatusMisdirectedRequest {
		t.Fatalf("rebinding Host: %d", status)
	}
	if status, out := r.http(t, "GET", "/api/v1/meta", "", nil); status != 200 || out["instance_id"] != r.info.InstanceID {
		t.Fatalf("meta: %d %v", status, out)
	}
	body := `{"terminal":"terminal"}`
	if status, out := r.http(t, "PUT", "/api/v1/settings/terminal", body, nil); status != 403 || code(out) != "token" {
		t.Fatalf("no token: %d %v", status, out)
	}
	if status, out := r.http(t, "PUT", "/api/v1/settings/terminal", body, map[string]string{"X-CCWRAP-Token": r.srv.token, "Origin": "https://evil.example"}); status != 403 || code(out) != "cross_site" {
		t.Fatalf("cross-site: %d %v", status, out)
	}
	if status, out := r.http(t, "PUT", "/api/v1/settings/terminal", body, map[string]string{"X-CCWRAP-Token": r.srv.token, "Sec-Fetch-Site": "cross-site"}); status != 403 || code(out) != "cross_site" {
		t.Fatalf("sec-fetch-site: %d %v", status, out)
	}
	if status, out := r.http(t, "DELETE", "/api/v1/meta", "", map[string]string{"X-CCWRAP-Token": r.srv.token}); status != http.StatusMethodNotAllowed || code(out) != "method_not_allowed" {
		t.Fatalf("wrong method: %d %v", status, out)
	}
	// Over the socket no token is needed.
	var meta map[string]any
	if err := getJSON(context.Background(), r.info.Socket, "/api/v1/meta", &meta); err != nil || meta["api"] != "v1" {
		t.Fatalf("socket meta: %v %v", err, meta)
	}
}

// startSession runs a real session supervisor registered under paths, as a
// launch would, in projectDir. stop ends its process.
func startSession(t *testing.T, paths app.Paths, id, projectDir string) (stop func()) {
	t.Helper()
	sp := paths.SessionPaths(id)
	if err := os.MkdirAll(sp.RuntimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	srv, err := supervisor.New(sp, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Run(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	client := control.NewClient(sp.SocketPath)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := client.Status(context.Background()); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("supervisor did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	sess, err := client.CreateSession(context.Background(), model.SessionCreateRequest{ID: id, ProjectDir: projectDir, LauncherPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := procidentity.Current()
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.Write(manifest.Path(sp.RuntimeDir), model.SessionManifest{
		SessionID: id, CreatedAt: sess.CreatedAt, State: sess.State, SupervisorPID: os.Getpid(), SupervisorIdentity: identity,
		ControlSocket: sp.SocketPath, ProxyListenAddr: sess.ProxyListenAddr, ProjectDir: projectDir,
	}); err != nil {
		t.Fatal(err)
	}
	return stop
}

// Sessions are listed from discovery, their API is reachable through the
// service, and the merged event stream announces new sessions and relays
// their events.
func TestSessionsAndEvents(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	proj := t.TempDir()
	startSession(t, paths, "aaaa000000000001", proj)
	r := startUI(t, paths, nil, time.Hour)

	status, out := r.http(t, "GET", "/api/v1/sessions", "", nil)
	list, _ := out["sessions"].([]any)
	if status != 200 || len(list) != 1 {
		t.Fatalf("sessions: %d %v", status, out)
	}
	first := list[0].(map[string]any)
	disp := first["display"].(map[string]any)
	// Listed under its resolved folder, as the Projects list has it.
	if first["project_dir"] != projects.Canonical(proj) || first["health"] != "ok" || disp["title"] != filepath.Base(proj) || disp["subtitle"] != "no profile" {
		t.Fatalf("summary = %v", first)
	}
	if status, sess := r.http(t, "GET", "/api/v1/sessions/aaaa000000000001/session", "", nil); status != 200 || sess["project_dir"] != proj {
		t.Fatalf("forwarded session: %d %v", status, sess)
	}
	if status, out := r.http(t, "GET", "/api/v1/sessions/ffff/session", "", nil); status != 404 || code(out) != "no_session" {
		t.Fatalf("unknown session: %d %v", status, out)
	}
	if status, out := r.http(t, "POST", "/api/v1/sessions/aaaa000000000001/capture", `{"bodies":true}`, nil); status != 403 || code(out) != "token" {
		t.Fatalf("forwarded write without token: %d %v", status, out)
	}
	if status, out := r.write(t, "POST", "/api/v1/sessions/aaaa000000000001/capture", `{"bodies":true}`); status != 200 || out["capture_bodies"] != true {
		t.Fatalf("forwarded write: %d %v", status, out)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", r.info.URL()+"api/v1/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	events := make(chan [2]string, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		typ := ""
		for sc.Scan() {
			switch line := sc.Text(); {
			case strings.HasPrefix(line, "event: "):
				typ = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				events <- [2]string{typ, strings.TrimPrefix(line, "data: ")}
			}
		}
	}()
	waitFor := func(typ, contains string) {
		t.Helper()
		for {
			select {
			case ev := <-events:
				if ev[0] == typ && strings.Contains(ev[1], contains) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("no %s event containing %q", typ, contains)
			}
		}
	}
	waitFor("hello", r.info.InstanceID)
	proj2 := t.TempDir()
	startSession(t, paths, "bbbb000000000002", proj2)
	waitFor("sessions.changed", "bbbb000000000002")
	// A capture toggle on the new session reaches the page as session.updated.
	time.Sleep(100 * time.Millisecond) // let the hub start following it
	if status, _ := r.write(t, "POST", "/api/v1/sessions/bbbb000000000002/capture", `{"telemetry":true}`); status != 200 {
		t.Fatalf("capture: %d", status)
	}
	waitFor("session.updated", `"capture_telemetry":true`)
	// Its end reaches the page with its final state, and the list greys it.
	if err := control.NewClient(paths.SessionPaths("bbbb000000000002").SocketPath).CloseSession(context.Background(), "bbbb000000000002", model.SessionCloseRequest{Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	waitFor("session.ended", `"state":"ended"`)
	waitFor("sessions.changed", `"state":"ended"`)
}

// Projects come from Claude Code's history; a launch runs this ccwrap in a
// known folder with a known profile, and nothing else.
func TestProjectsAndLaunch(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	claudeDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	// Claude Code records folders resolved (macOS's temp dir is a symlink).
	proj := projects.Canonical(t.TempDir())
	cfg, _ := json.Marshal(map[string]any{"projects": map[string]any{proj: map[string]any{"hasTrustDialogAccepted": true}}, "deepLinkTerminal": "iTerm"})
	if err := os.WriteFile(filepath.Join(claudeDir, ".claude.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	profilesJSON := `{"default":"gw","profiles":{"gw":{"provider":"Gateway","base_url":"https://gw.example","auth":{"mode":"ccwrap_bearer","key":"secret-key"}}}}`
	if err := os.WriteFile(filepath.Join(paths.StateDir, "profiles.json"), []byte(profilesJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	apps := t.TempDir()
	for _, b := range []string{"Terminal.app", "iTerm.app"} {
		_ = os.MkdirAll(filepath.Join(apps, b), 0o755)
	}
	installedTerminals = func() []termlaunch.Installation { return termlaunch.InstalledIn([]string{apps}) }
	var launched []termlaunch.Request
	var usedTerminal string
	launchTerminal = func(in termlaunch.Installation, req termlaunch.Request, scriptDir string) error {
		launched = append(launched, req)
		usedTerminal = in.ID
		return nil
	}
	t.Cleanup(func() { installedTerminals, launchTerminal = termlaunch.Installed, termlaunch.Launch })

	r := startUI(t, paths, nil, time.Hour)
	status, out := r.http(t, "GET", "/api/v1/projects", "", nil)
	list, _ := out["projects"].([]any)
	if status != 200 || len(list) != 1 || list[0].(map[string]any)["path"] != proj || list[0].(map[string]any)["trusted"] != true {
		t.Fatalf("projects: %d %v", status, out)
	}
	status, prof := r.http(t, "GET", "/api/v1/profiles", "", nil)
	if status != 200 || prof["default"] != "gw" || strings.Contains(mustJSON(prof), "secret-key") {
		t.Fatalf("profiles: %d %v", status, prof)
	}

	// A conversation Claude Code keeps for the folder, and one it does not.
	conv, gone := "0b6c2a4e-5f1d-4c3b-9a8e-7d6f5e4c3b2a", "0b6c2a4e-5f1d-4c3b-9a8e-000000000000"
	if err := os.MkdirAll(projects.ConversationDir(claudeDir, proj), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projects.ConversationDir(claudeDir, proj), conv+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body   string
		status int
		code   string
	}{
		{`{"path":` + jsonString(proj) + `,"mode":"later"}`, 400, "usage"},
		{`{"path":"/somewhere/else","mode":"new"}`, 404, "unknown_project"},
		{`{"path":` + jsonString(proj) + `,"profile":"nope","mode":"new"}`, 422, "unknown_profile"},
		{`{"path":` + jsonString(proj) + `,"mode":"new","session":"` + conv + `"}`, 400, "usage"},
		{`{"path":` + jsonString(proj) + `,"mode":"resume","session":"not-a-session"}`, 400, "usage"},
		{`{"path":` + jsonString(proj) + `,"mode":"resume","session":"` + gone + `"}`, 404, "unknown_conversation"},
	} {
		if status, out := r.write(t, "POST", "/api/v1/projects/launch", tc.body); status != tc.status || code(out) != tc.code {
			t.Errorf("%s: %d %v", tc.body, status, out)
		}
	}
	if len(launched) != 0 {
		t.Fatal("refused launches must not run anything")
	}
	status, out = r.write(t, "POST", "/api/v1/projects/launch", `{"path":`+jsonString(proj)+`,"profile":"gw","mode":"continue"}`)
	if status != 200 || out["terminal"] != "iTerm" {
		t.Fatalf("launch: %d %v", status, out)
	}
	if len(launched) != 1 || usedTerminal != "iterm" || launched[0].Dir != proj || launched[0].Exe != "/usr/local/bin/ccwrap" || strings.Join(launched[0].Args, " ") != "--profile gw -- --continue" {
		t.Fatalf("launched %+v in %s", launched, usedTerminal)
	}
	if status, out := r.write(t, "POST", "/api/v1/projects/launch", `{"path":`+jsonString(proj)+`,"mode":"new"}`); status != 429 || code(out) != "too_fast" {
		t.Fatalf("second launch within a second: %d %v", status, out)
	}
	// A second later, resuming a kept conversation passes its ID on.
	time.Sleep(1100 * time.Millisecond)
	status, out = r.write(t, "POST", "/api/v1/projects/launch", `{"path":`+jsonString(proj)+`,"profile":"gw","mode":"resume","session":"`+conv+`"}`)
	if status != 200 || out["mode"] != "resume" || len(launched) != 2 || strings.Join(launched[1].Args, " ") != "--profile gw -- --resume "+conv {
		t.Fatalf("resume: %d %v %+v", status, out, launched)
	}

	if status, out := r.write(t, "PUT", "/api/v1/settings/terminal", `{"terminal":"terminal"}`); status != 200 || out["current"] != "terminal" || out["claude_choice"] != "iterm" {
		t.Fatalf("set terminal: %d %v", status, out)
	}
	if status, out := r.write(t, "PUT", "/api/v1/settings/terminal", `{"terminal":"ghostty"}`); status != 422 || code(out) != "unknown_terminal" {
		t.Fatalf("uninstalled terminal: %d %v", status, out)
	}
}

// fakeSession registers a running session whose control socket answers
// what the service asks: its status, the session (in projectDir, in Claude
// Code conversation claudeSession) and a quiet event stream.
func fakeSession(t *testing.T, paths app.Paths, id, projectDir, claudeSession string) {
	t.Helper()
	sp := paths.SessionPaths(id)
	if err := os.MkdirAll(sp.RuntimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sp.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.StatusResponse{SessionID: id, SocketPath: sp.SocketPath})
	})
	mux.HandleFunc("GET /api/v1/session", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.Session{ID: id, State: model.StateActive, ProjectDir: projectDir, ClaudeSessionID: claudeSession, CreatedAt: now})
	})
	mux.HandleFunc("GET /api/v1/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	identity, err := procidentity.Current()
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.Write(manifest.Path(sp.RuntimeDir), model.SessionManifest{
		SessionID: id, CreatedAt: now, State: model.StateActive, SupervisorPID: os.Getpid(), SupervisorIdentity: identity,
		ControlSocket: sp.SocketPath, ProjectDir: projectDir,
	}); err != nil {
		t.Fatal(err)
	}
}

// The Resume list holds a folder's conversations and marks the ones a
// running session is in; a launch never resumes one of those, which would
// put a second Claude Code on its transcript.
func TestProjectConversations(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	claudeDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	proj := projects.Canonical(t.TempDir())
	cfg, _ := json.Marshal(map[string]any{"projects": map[string]any{proj: map[string]any{"hasTrustDialogAccepted": true}}})
	if err := os.WriteFile(filepath.Join(claudeDir, ".claude.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	open, idle := "aaaaaaaa-0000-4000-8000-000000000001", "bbbbbbbb-0000-4000-8000-000000000002"
	conv := projects.ConversationDir(claudeDir, proj)
	if err := os.MkdirAll(conv, 0o700); err != nil {
		t.Fatal(err)
	}
	for id, line := range map[string]string{
		open: `{"type":"user","cwd":` + jsonString(proj) + `,"timestamp":"2026-10-30T09:05:00Z"}` + "\n" + `{"type":"ai-title","aiTitle":"Open work"}`,
		idle: `{"type":"user","cwd":` + jsonString(proj) + `,"timestamp":"2026-10-30T09:01:00Z"}` + "\n" + `{"type":"ai-title","aiTitle":"Earlier work"}`,
	} {
		if err := os.WriteFile(filepath.Join(conv, id+".jsonl"), []byte(line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(paths.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeSession(t, paths, "cccc000000000003", proj, open)
	apps := t.TempDir()
	_ = os.MkdirAll(filepath.Join(apps, "Terminal.app"), 0o755)
	installedTerminals = func() []termlaunch.Installation { return termlaunch.InstalledIn([]string{apps}) }
	var launched []termlaunch.Request
	launchTerminal = func(in termlaunch.Installation, req termlaunch.Request, scriptDir string) error {
		launched = append(launched, req)
		return nil
	}
	t.Cleanup(func() { installedTerminals, launchTerminal = termlaunch.Installed, termlaunch.Launch })
	r := startUI(t, paths, nil, time.Hour)

	status, out := r.http(t, "GET", "/api/v1/projects/conversations?path="+url.QueryEscape(proj), "", nil)
	list, _ := out["conversations"].([]any)
	if status != 200 || len(list) != 2 {
		t.Fatalf("conversations: %d %v", status, out)
	}
	first, second := list[0].(map[string]any), list[1].(map[string]any)
	if first["id"] != open || first["title"] != "Open work" || mustJSON(first["open_in"]) != `["cccc000000000003"]` {
		t.Errorf("open conversation = %v", first)
	}
	if second["id"] != idle || second["open_in"] != nil {
		t.Errorf("idle conversation = %v", second)
	}
	for _, tc := range []struct {
		query  string
		status int
		code   string
	}{
		{"", 400, "usage"},
		{"?path=" + url.QueryEscape("/somewhere/else"), 404, "unknown_project"},
	} {
		if status, out := r.http(t, "GET", "/api/v1/projects/conversations"+tc.query, "", nil); status != tc.status || code(out) != tc.code {
			t.Errorf("%q: %d %v", tc.query, status, out)
		}
	}

	if status, out := r.write(t, "POST", "/api/v1/projects/launch", `{"path":`+jsonString(proj)+`,"mode":"resume","session":"`+open+`"}`); status != 409 || code(out) != "conversation_open" {
		t.Fatalf("resuming the open conversation: %d %v", status, out)
	}
	if len(launched) != 0 {
		t.Fatal("a refused launch ran something")
	}
	if status, out := r.write(t, "POST", "/api/v1/projects/launch", `{"path":`+jsonString(proj)+`,"mode":"resume","session":"`+idle+`"}`); status != 200 || len(launched) != 1 || strings.Join(launched[0].Args, " ") != "-- --resume "+idle {
		t.Fatalf("resuming another conversation: %d %v %+v", status, out, launched)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// With no page and no session, the service exits after the idle timeout.
func TestIdleExit(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	r := startUI(t, paths, nil, 200*time.Millisecond)
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not exit when idle")
	}
}

// A session launch starts ccwrap ui as its child and lives on for hours.
// When the ui exits first (ccwrap ui stop, a replacement, a lost start
// race), the starter reaps it instead of keeping a zombie until the
// session ends.
func TestStartReapsTheService(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("zombies are Unix's: Windows frees an exited child once its handle closes")
	}
	paths := testutil.ShortAppPaths(t, "ui.sock")
	exe := exitingProgram(t, "exits-at-once", 0)
	if err := start(paths, exe); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond) // the child exits at once
	deadline := time.Now().Add(3 * time.Second)
	for n := zombieChildren(t); n > 0; n = zombieChildren(t) {
		if time.Now().After(deadline) {
			t.Fatalf("%d zombie child(ren) left after the started service exited", n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// jsonString is s as a JSON string; Windows paths carry backslashes.
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// exitingProgram writes a program that exits with code at once: a shell
// script, or on Windows a batch file.
func exitingProgram(t *testing.T, name string, code int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	body := fmt.Sprintf("#!/bin/sh\nexit %d\n", code)
	if runtime.GOOS == "windows" {
		path += ".bat"
		body = fmt.Sprintf("@exit /b %d\r\n", code)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// zombieChildren counts this process's children that exited unreaped.
func zombieChildren(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "ppid=,stat=").Output()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == strconv.Itoa(os.Getpid()) && strings.HasPrefix(f[1], "Z") {
			n++
		}
	}
	return n
}

// ui.log is appended to by every start. Past maxUILogBytes it is moved to
// ui.log.1 (replacing the one before) when the next ui starts, so the logs
// of past runs do not pile up.
func TestStartRotatesALargeLog(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	if err := os.MkdirAll(Dir(paths), 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(Dir(paths), logFile)
	big := make([]byte, maxUILogBytes+1)
	if err := os.WriteFile(logPath, big, 0o600); err != nil {
		t.Fatal(err)
	}
	exe := exitingProgram(t, "exits-at-once", 0)
	if err := start(paths, exe); err != nil {
		t.Fatal(err)
	}
	old, err := os.Stat(logPath + ".1")
	if err != nil || old.Size() != int64(len(big)) {
		t.Fatalf("ui.log.1 = %v, %v; want the previous log, %d bytes", old, err, len(big))
	}
	if cur, err := os.Stat(logPath); err != nil || cur.Size() >= int64(len(big)) {
		t.Fatalf("ui.log = %v, %v; want a fresh log", cur, err)
	}
}

// Ensure reuses a running service of the same version and executable, even
// when the caller names the executable through a symlink.
func TestEnsureReusesMatchingService(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	dir := t.TempDir()
	real := filepath.Join(dir, "ccwrap")
	if err := os.WriteFile(real, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "ccwrap-link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	resolved, _ := filepath.EvalSymlinks(real)
	srv := New(Options{Paths: paths, Version: "test", Exe: resolved, Logger: log.New(io.Discard, "", 0)})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := Running(context.Background(), paths); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	info, err := Ensure(context.Background(), paths, link, "test", time.Second)
	if err != nil || info.InstanceID != srv.Info().InstanceID {
		t.Fatalf("Ensure = %+v, %v; want the running instance %s", info, err, srv.Info().InstanceID)
	}
}

// startLegacySession registers a session whose supervisor predates /api/v1:
// it answers the control status but nothing under /api/v1.
func startLegacySession(t *testing.T, paths app.Paths, id string) {
	t.Helper()
	sp := paths.SessionPaths(id)
	if err := os.MkdirAll(sp.RuntimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sp.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.StatusResponse{SessionID: id, SocketPath: sp.SocketPath})
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	identity, err := procidentity.Current()
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.Write(manifest.Path(sp.RuntimeDir), model.SessionManifest{
		SessionID: id, CreatedAt: time.Now(), State: model.StateActive, SupervisorPID: os.Getpid(), SupervisorIdentity: identity,
		ControlSocket: sp.SocketPath,
	}); err != nil {
		t.Fatal(err)
	}
}

// listed polls the session list until match accepts it.
func (r *running) listed(t *testing.T, what string, match func(map[string]map[string]any) bool) map[string]map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, out := r.http(t, "GET", "/api/v1/sessions", "", nil)
		byID := map[string]map[string]any{}
		list, _ := out["sessions"].([]any)
		for _, v := range list {
			sum := v.(map[string]any)
			byID[sum["id"].(string)] = sum
		}
		if match(byID) {
			return byID
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: sessions = %v", what, byID)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Legacy sessions are not listed. An ended session stays, greyed out, for
// EndedRetention — whether it says it ended or its process went away — and
// is then dropped.
func TestSessionListHidesLegacyAndKeepsEndedForAWhile(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	gone := exitedPID(t)
	startLegacySession(t, paths, "cccc000000000003")
	stopA := startSession(t, paths, "aaaa000000000001", t.TempDir())
	_ = startSession(t, paths, "bbbb000000000002", t.TempDir())
	srv := New(Options{
		Paths: paths, Version: "test", Exe: "/usr/local/bin/ccwrap", Logger: log.New(io.Discard, "", 0),
		IdleTimeout: time.Hour, PollInterval: 30 * time.Millisecond, EndedRetention: 2 * time.Second,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	var r *running
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if info, ok := Running(context.Background(), paths); ok {
			r = &running{srv: srv, info: info, done: done}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ui service did not start")
		}
	}

	byID := r.listed(t, "both sessions", func(m map[string]map[string]any) bool { return len(m) == 2 })
	if _, ok := byID["cccc000000000003"]; ok {
		t.Fatal("a legacy session is listed")
	}

	// A session that says it ended.
	if err := control.NewClient(paths.SessionPaths("bbbb000000000002").SocketPath).CloseSession(context.Background(), "bbbb000000000002", model.SessionCloseRequest{Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	// A session whose process went away.
	stopA()
	supervisorExited(t, paths, "aaaa000000000001", gone)
	byID = r.listed(t, "both ended", func(m map[string]map[string]any) bool {
		return m["aaaa000000000001"]["state"] == "ended" && m["bbbb000000000002"]["state"] == "ended"
	})
	for id, sum := range byID {
		if sum["ended_at"] == nil || sum["display"].(map[string]any)["badge"] != nil {
			t.Errorf("%s ended: %v", id, sum)
		}
	}
	r.listed(t, "ended sessions dropped", func(m map[string]map[string]any) bool { return len(m) == 0 })
}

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

// supervisorExited rewrites session id's manifest to name pid, a process
// that has ended, as its supervisor: what a crash leaves. The test's
// supervisors run inside the test process, which outlives them.
func supervisorExited(t *testing.T, paths app.Paths, id string, pid int) {
	t.Helper()
	path := manifest.Path(paths.SessionPaths(id).RuntimeDir)
	m, err := manifest.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	m.SupervisorPID = pid
	// The service under test reads this file on every poll, and Windows
	// refuses to replace a file someone has open: try again past that moment.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if err = manifest.Write(path, m); err == nil || time.Now().After(deadline) {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

// A session that stops answering while its supervisor's process is still
// there has not ended: it keeps its row, marked unreachable, and its API says
// why it cannot be reached. Once the supervisor is known to be gone, the row
// is an ended session's.
func TestSessionThatStopsAnsweringIsUnreachableNotEnded(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	const id = "aaaa000000000001"
	stop := startSession(t, paths, id, t.TempDir())
	r := startUI(t, paths, nil, time.Hour)
	before := r.listed(t, "the session", func(m map[string]map[string]any) bool { return m[id] != nil })[id]
	was := before["state"]
	if was == "ended" || before["health"] != "ok" {
		t.Fatalf("the session to begin with: %v", before)
	}

	stop() // the supervisor is gone; the process it ran in, and its manifest, are not
	row := r.listed(t, "unreachable", func(m map[string]map[string]any) bool { return m[id]["unreachable"] == true })[id]
	if row["state"] != was || row["ended_at"] != nil || row["health"] != "warn" || row["display"].(map[string]any)["badge"] != "unreachable" {
		t.Fatalf("a session that stopped answering: %v", row)
	}
	status, out := r.http(t, "GET", "/api/v1/sessions/"+id+"/session", "", nil)
	if message, _ := out["error"].(map[string]any)["message"].(string); status != 503 || code(out) != "session_unreachable" || !strings.Contains(message, "session "+id+" is not answering: control socket") {
		t.Fatalf("its API: %d %v", status, out)
	}

	supervisorExited(t, paths, id, exitedPID(t))
	row = r.listed(t, "ended", func(m map[string]map[string]any) bool { return m[id]["state"] == "ended" })[id]
	// It ends with the health it last reported, not the one shown while it
	// was out of reach.
	if row["unreachable"] != nil || row["ended_at"] == nil || row["display"].(map[string]any)["badge"] != nil || row["health"] != "ok" {
		t.Fatalf("a session whose supervisor is gone: %v", row)
	}
	if status, out := r.http(t, "GET", "/api/v1/sessions/"+id+"/session", "", nil); status != 404 || code(out) != "no_session" {
		t.Fatalf("its API once it ended: %d %v", status, out)
	}
}

// A scan that fails has found nothing out. The sessions listed keep their
// rows, marked unreachable; none of them is ended on the strength of it.
func TestSessionsKeepTheirRowsWhenAScanFails(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	const id = "aaaa000000000001"
	startSession(t, paths, id, t.TempDir())
	r := startUI(t, paths, nil, time.Hour)
	before := r.listed(t, "the session", func(m map[string]map[string]any) bool { return m[id] != nil })[id]

	// A runtime dir other users can write to is one discovery refuses to read.
	testutil.MakeWritableByOthers(t, paths.RuntimeDir)
	row := r.listed(t, "unreachable", func(m map[string]map[string]any) bool { return m[id]["unreachable"] == true })[id]
	if row["state"] != before["state"] || row["ended_at"] != nil {
		t.Fatalf("a session the service could not look for: %v", row)
	}
	if !testutil.HasUnixPermissions() {
		return
	}
	if err := os.Chmod(paths.RuntimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	row = r.listed(t, "answering again", func(m map[string]map[string]any) bool { return m[id] != nil && m[id]["unreachable"] == nil })[id]
	if row["state"] != before["state"] || row["health"] != before["health"] || row["ended_at"] != nil {
		t.Fatalf("the session once scans work again: %v", row)
	}
}

// An edit to a profile says of a session it could not reach that the session
// is not answering; "no longer running" is for a session that is gone.
func TestProfileEditSaysWhyASessionWasNotReached(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	if err := os.MkdirAll(paths.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.StateDir, "profiles.json"), []byte(`{"default":"gw","profiles":{"gw":{"provider":"Gateway","base_url":"https://gw.example","auth":{"mode":"ccwrap_bearer","key":"k"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const id = "aaaa000000000001"
	stop := startSession(t, paths, id, t.TempDir())
	if err := control.NewClient(paths.SessionPaths(id).SocketPath).SetRoute(context.Background(), id, model.SessionRouteRequest{
		APIBaseURL: "https://gw.example/", RouteClass: model.RouteClassThirdPartyHidden, ActiveProfileName: "gw", FailPolicy: model.FailClosed,
	}); err != nil {
		t.Fatal(err)
	}
	r := startUI(t, paths, nil, time.Hour)
	r.listed(t, "the session", func(m map[string]map[string]any) bool { return m[id]["profile"] == "gw" })
	stop() // the supervisor is gone; the process it ran in, and its manifest, are not
	r.listed(t, "unreachable", func(m map[string]map[string]any) bool { return m[id]["unreachable"] == true })

	status, out := r.write(t, "PATCH", "/api/v1/profiles/gw", `{"provider":"Gateway 2"}`)
	applied, _ := out["applied"].([]any)
	if status != 200 || len(applied) != 1 {
		t.Fatalf("edit: %d %v", status, out)
	}
	a := applied[0].(map[string]any)
	if message, _ := a["message"].(string); a["session_id"] != id || a["result"] != "unreachable" || !strings.Contains(message, "session "+id+" is not answering") {
		t.Fatalf("applied: %v", a)
	}
}

// A session that said it ended and then stopped answering has ended: that is
// how every session leaves, its supervisor's process outliving the control
// socket for a moment. It never shows as unreachable on the way.
func TestSessionThatSaidItEndedIsEndedWhenItStopsAnswering(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	const id = "aaaa000000000001"
	stop := startSession(t, paths, id, t.TempDir())
	// The list is refreshed only when this test asks for it, so that nothing
	// summarizes the session between its last word and its silence.
	srv := New(Options{
		Paths: paths, Version: "test", Exe: "/usr/local/bin/ccwrap", Logger: log.New(io.Discard, "", 0),
		IdleTimeout: time.Hour, PollInterval: time.Hour,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	var r *running
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if info, ok := Running(context.Background(), paths); ok {
			r = &running{srv: srv, info: info, done: done}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ui service did not start")
		}
	}
	list := func() map[string]any {
		t.Helper()
		_, out := r.http(t, "GET", "/api/v1/sessions", "", nil)
		for _, v := range out["sessions"].([]any) {
			if sum := v.(map[string]any); sum["id"] == id {
				return sum
			}
		}
		t.Fatalf("the session is not listed: %v", out)
		return nil
	}
	if row := list(); row["state"] == "ended" {
		t.Fatalf("the session: %v", row)
	}

	// Follow the page's event stream until the session's own events come
	// through it, then let the session end.
	sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer scancel()
	req, _ := http.NewRequestWithContext(sctx, "GET", r.info.URL()+"api/v1/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	events := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			if typ, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				events <- typ
			}
		}
	}()
	seen := func(typ string, within time.Duration) bool {
		timeout := time.After(within)
		for {
			select {
			case got := <-events:
				if got == typ {
					return true
				}
			case <-timeout:
				return false
			case <-sctx.Done():
				return false
			}
		}
	}
	relayed := false
	for try := 0; try < 20 && !relayed; try++ {
		if status, _ := r.write(t, "POST", "/api/v1/sessions/"+id+"/capture", `{"telemetry":`+strconv.FormatBool(try%2 == 0)+`}`); status != 200 {
			t.Fatalf("capture: %d", status)
		}
		relayed = seen("session.updated", 300*time.Millisecond)
	}
	if !relayed {
		t.Fatal("the session's events never reached the page")
	}
	if err := control.NewClient(paths.SessionPaths(id).SocketPath).CloseSession(context.Background(), id, model.SessionCloseRequest{Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	if !seen("session.ended", 5*time.Second) {
		t.Fatal("the session's end never reached the page")
	}
	stop() // the supervisor is gone; the process it ran in, and its manifest, are not

	row := list()
	if row["state"] != "ended" || row["ended_at"] == nil || row["unreachable"] != nil {
		t.Fatalf("a session that said it ended, then stopped answering: %v", row)
	}
}

// A session's health and badge come from its open issues.
func TestSessionSummaryShowsIssues(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	startSession(t, paths, "aaaa000000000001", t.TempDir())
	client := control.NewClient(paths.SessionPaths("aaaa000000000001").SocketPath)
	if err := client.SetRoute(context.Background(), "aaaa000000000001", model.SessionRouteRequest{
		APIBaseURL: "https://gw.example/", RouteClass: model.RouteClassThirdPartyHidden, AuthBootstrap: model.AuthBootstrapMissing,
		ActiveProfileName: "gw", MissingAuthEnv: "GW_KEY", FailPolicy: model.FailClosed,
	}); err != nil {
		t.Fatal(err)
	}
	r := startUI(t, paths, nil, time.Hour)
	sum := r.listed(t, "the session", func(m map[string]map[string]any) bool { return len(m) == 1 })["aaaa000000000001"]
	if sum["health"] != "warn" || sum["profile"] != "gw" || sum["display"].(map[string]any)["badge"] != "1 issue" || sum["display"].(map[string]any)["subtitle"] != "gw" {
		t.Fatalf("summary = %v", sum)
	}
}

// The Profiles page's API: add, read, edit, set default, remove — writes
// need the token, nothing returns a key, and validation errors name the
// fields at fault.
func TestProfilesAPI(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	r := startUI(t, paths, nil, time.Hour)
	add := `{"name":"gw","provider":"Gateway","base_url":"https://gw.example","auth":{"mode":"ccwrap_bearer","key":"sk-very-secret"}}`
	if status, out := r.http(t, "POST", "/api/v1/profiles", add, nil); status != 403 || code(out) != "token" {
		t.Fatalf("add without token: %d %v", status, out)
	}
	status, out := r.write(t, "POST", "/api/v1/profiles", add)
	if status != http.StatusCreated || out["default"] != "official" || strings.Contains(mustJSON(out), "sk-very-secret") {
		t.Fatalf("add: %d %v", status, out)
	}
	if prof := out["profile"].(map[string]any); prof["name"] != "gw" || prof["is_default"] != false || len(prof["sessions"].([]any)) != 0 {
		t.Fatalf("added profile: %v", prof)
	}
	if status, out := r.write(t, "POST", "/api/v1/profiles", add); status != http.StatusConflict || code(out) != "conflict" {
		t.Fatalf("duplicate: %d %v", status, out)
	}

	status, list := r.http(t, "GET", "/api/v1/profiles", "", nil)
	items, _ := list["profiles"].([]any)
	if status != 200 || len(items) != 2 || list["path"] != filepath.Join(paths.StateDir, "profiles.json") || strings.Contains(mustJSON(list), "sk-very-secret") {
		t.Fatalf("list: %d %v", status, list)
	}
	if status, one := r.http(t, "GET", "/api/v1/profiles/gw", "", nil); status != 200 || one["base_url"] != "https://gw.example" || one["auth"].(map[string]any)["has_inline_key"] != true {
		t.Fatalf("get: %d %v", status, one)
	}
	if status, out := r.http(t, "GET", "/api/v1/profiles/nope", "", nil); status != 404 || code(out) != "not_found" {
		t.Fatalf("get unknown: %d %v", status, out)
	}

	status, out = r.write(t, "PATCH", "/api/v1/profiles/gw", `{"base_url":"https://gw.example/anthropic"}`)
	if status != 200 || out["profile"].(map[string]any)["base_url"] != "https://gw.example/anthropic" || len(out["applied"].([]any)) != 0 {
		t.Fatalf("edit: %d %v", status, out)
	}
	if status, out := r.write(t, "PATCH", "/api/v1/profiles/gw", `{"name":"other"}`); status != 400 || code(out) != "usage" {
		t.Fatalf("rename: %d %v", status, out)
	}
	status, out = r.write(t, "PATCH", "/api/v1/profiles/gw", `{"base_url":"ftp://nope"}`)
	if e, _ := out["error"].(map[string]any); status != 422 || code(out) != "validation_error" || e["paths"] == nil {
		t.Fatalf("invalid edit: %d %v", status, out)
	}

	if status, out := r.write(t, "POST", "/api/v1/profiles/gw/default", ""); status != 200 || out["default"] != "gw" {
		t.Fatalf("set default: %d %v", status, out)
	}
	if status, out := r.write(t, "DELETE", "/api/v1/profiles/gw", `{"confirm_name":"gx"}`); status != 400 || code(out) != "usage" {
		t.Fatalf("remove unconfirmed: %d %v", status, out)
	}
	status, out = r.write(t, "DELETE", "/api/v1/profiles/gw", `{"confirm_name":"gw"}`)
	if status != 200 || out["removed"] != "gw" || out["default"] != "official" {
		t.Fatalf("remove: %d %v", status, out)
	}
	req, _ := http.NewRequest("PUT", r.info.URL()+"api/v1/profiles/official", nil)
	req.Header.Set("X-CCWRAP-Token", r.srv.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "GET, PATCH, DELETE" {
		t.Fatalf("wrong method: %d allow=%q", resp.StatusCode, resp.Header.Get("Allow"))
	}
}

// Editing a profile a session runs on applies it to that session; the list
// shows which sessions use each profile.
func TestProfileEditReachesItsSessions(t *testing.T) {
	paths := testutil.ShortAppPaths(t, "ui.sock")
	if err := os.MkdirAll(paths.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.StateDir, "profiles.json"), []byte(`{"default":"gw","profiles":{"gw":{"provider":"Gateway","base_url":"https://gw.example","auth":{"mode":"ccwrap_bearer","key":"k"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	startSession(t, paths, "aaaa000000000001", t.TempDir())
	if err := control.NewClient(paths.SessionPaths("aaaa000000000001").SocketPath).SetRoute(context.Background(), "aaaa000000000001", model.SessionRouteRequest{
		APIBaseURL: "https://gw.example/", RouteClass: model.RouteClassThirdPartyHidden, ActiveProfileName: "gw", FailPolicy: model.FailClosed,
	}); err != nil {
		t.Fatal(err)
	}
	r := startUI(t, paths, nil, time.Hour)
	r.listed(t, "the session", func(m map[string]map[string]any) bool { return m["aaaa000000000001"]["profile"] == "gw" })
	_, list := r.http(t, "GET", "/api/v1/profiles", "", nil)
	if gw := list["profiles"].([]any)[0].(map[string]any); gw["name"] != "gw" || mustJSON(gw["sessions"]) != `["aaaa000000000001"]` {
		t.Fatalf("list: %v", list)
	}
	status, out := r.write(t, "PATCH", "/api/v1/profiles/gw", `{"provider":"Gateway 2"}`)
	applied, _ := out["applied"].([]any)
	if status != 200 || len(applied) != 1 {
		t.Fatalf("edit: %d %v", status, out)
	}
	// The test session has no launch context, so it answers with its
	// refusal — which shows the switch reached it.
	if a := applied[0].(map[string]any); a["session_id"] != "aaaa000000000001" || a["result"] != "rejected_invalid" {
		t.Fatalf("applied: %v", a)
	}
}

// A connection test is kept as the profile's last test until the profile
// changes; tests of unknown profiles say so.
func TestProfileTests(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // tests of an inherit egress read Claude settings
	var probed profiles.Profile
	probeProfile = func(p profiles.Profile, _ profiletest.ProbeOptions) profiletest.ProbeResult {
		probed = p
		return profiletest.ProbeResult{Profile: p.Name, Status: profiletest.StatusAuthFail, HTTPStatus: 401, Latency: 230 * time.Millisecond,
			ModelSent: "glm-4.6", Err: "401 Unauthorized: invalid api key"}
	}
	var egressProbed profiles.Profile
	probeEgress = func(p profiles.Profile, _ profiletest.EgressProbeOptions) profiletest.EgressProbeResult {
		egressProbed = p
		return profiletest.EgressProbeResult{}
	}
	t.Cleanup(func() { probeProfile, probeEgress = profiletest.Probe, profiletest.ProbeEgress })
	paths := testutil.ShortAppPaths(t, "ui.sock")
	r := startUI(t, paths, nil, time.Hour)
	if status, _ := r.write(t, "POST", "/api/v1/profiles", `{"name":"gw","base_url":"https://gw.example","auth":{"mode":"ccwrap_bearer","key":"k"}}`); status != http.StatusCreated {
		t.Fatalf("add: %d", status)
	}
	status, out := r.write(t, "POST", "/api/v1/profiles/gw/test", "")
	if status != 200 || out["status"] != "AUTH_FAIL" || out["text"] != "401 Unauthorized: invalid api key · model glm-4.6 · 230 ms" || probed.Auth == nil || probed.Auth.Key != "k" {
		t.Fatalf("test: %d %v (probed %+v)", status, out, probed)
	}
	if _, one := r.http(t, "GET", "/api/v1/profiles/gw", "", nil); one["last_test"].(map[string]any)["text"] != "401 Unauthorized: invalid api key · model glm-4.6 · 230 ms" {
		t.Fatalf("last test not kept: %v", one)
	}
	r.write(t, "PATCH", "/api/v1/profiles/gw", `{"auth":{"key_source":"inline","key":"k2"}}`)
	if _, one := r.http(t, "GET", "/api/v1/profiles/gw", "", nil); one["last_test"] != nil {
		t.Fatalf("an edit keeps the old test: %v", one)
	}
	if status, out := r.write(t, "POST", "/api/v1/profiles/nope/test", ""); status != 404 || code(out) != "not_found" {
		t.Fatalf("unknown: %d %v", status, out)
	}
	if status, out := r.write(t, "POST", "/api/v1/profiles/inherit-env/test", ""); status != 404 || !strings.Contains(mustJSON(out), "inherit-env credentials missing") {
		t.Fatalf("inherit-env without env: %d %v", status, out)
	}

	if status, out := r.write(t, "POST", "/api/v1/profiles/gw/test-egress", `{"egress":{"mode":"direct","url":"http://p:1"}}`); status != 422 || code(out) != "validation_error" {
		t.Fatalf("bad egress: %d %v", status, out)
	}
	if status, _ := r.write(t, "POST", "/api/v1/profiles/gw/test-egress", `{"egress":{"mode":"http","url":"http://proxy.example:8080"}}`); status != 200 || egressProbed.Egress.URL != "http://proxy.example:8080" {
		t.Fatalf("draft egress: %d %+v", status, egressProbed)
	}
	if status, _ := r.write(t, "POST", "/api/v1/profiles/gw/test-egress", ""); status != 200 || egressProbed.Egress.Mode != "" {
		t.Fatalf("saved egress: %d %+v", status, egressProbed)
	}
	// A new profile's form tests its egress before there is a profile.
	if status, out := r.write(t, "POST", "/api/v1/egress-test", ""); status != 400 || code(out) != "usage" {
		t.Fatalf("draft without egress: %d %v", status, out)
	}
	if status, _ := r.write(t, "POST", "/api/v1/egress-test", `{"egress":{"mode":"socks5","url":"socks5://127.0.0.1:1080"}}`); status != 200 || egressProbed.Egress.URL != "socks5://127.0.0.1:1080" || egressProbed.Name != "" {
		t.Fatalf("draft egress: %d %+v", status, egressProbed)
	}
	if _, list := r.http(t, "GET", "/api/v1/profiles", "", nil); list["display_path"] == nil {
		t.Fatalf("list has no display_path: %v", list)
	}
}
