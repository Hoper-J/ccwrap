package uiservice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Hoper-J/ccwrap/internal/control"
	"github.com/Hoper-J/ccwrap/internal/discovery"
	"github.com/Hoper-J/ccwrap/internal/model"
	"github.com/Hoper-J/ccwrap/internal/profileapi"
	"github.com/Hoper-J/ccwrap/internal/profiles"
	"github.com/Hoper-J/ccwrap/internal/profiletest"
	"github.com/Hoper-J/ccwrap/internal/ui"
	"github.com/Hoper-J/ccwrap/internal/unmapped"
)

// The Profiles page's API. Edits go through profileapi; an edit to a
// profile sessions are running on is applied to them right away.

// maxProfileBody bounds a profile request body.
const maxProfileBody = 1 << 20

// profileView is a profile as the Profiles page shows it: its safe view (no
// key, no key_env name), whether it is the default, the running sessions on
// it, and its last test in this service's lifetime.
type profileView struct {
	profiles.SafeCatalogItem
	IsDefault bool      `json:"is_default"`
	Sessions  []string  `json:"sessions"`
	LastTest  *lastTest `json:"last_test,omitempty"`
	// Unaliased is the Claude models sessions on this profile sent with no
	// alias (GET /profiles/{name} only): suggestions for new alias rows.
	Unaliased []string `json:"unaliased,omitempty"`
}

// lastTest is a profile's latest connection test. Kept in memory only: a
// restarted service shows profiles as not tested.
type lastTest struct {
	At time.Time `json:"at"`
	// Status is the probe's status (OK, AUTH_FAIL, TIMEOUT, ...) and Text
	// the line to show next to it: "glm-4.6 · 230 ms".
	Status string          `json:"status"`
	Text   string          `json:"text"`
	Result json.RawMessage `json:"result"`
}

// testRecord holds the last tests by profile name.
type testRecord struct {
	mu    sync.Mutex
	tests map[string]lastTest
}

func (r *testRecord) get(name string) *lastTest {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.tests[name]; ok {
		return &t
	}
	return nil
}

func (r *testRecord) set(name string, t lastTest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tests == nil {
		r.tests = map[string]lastTest{}
	}
	r.tests[name] = t
}

// forget drops a profile's test: after an edit it describes a profile that
// is gone.
func (r *testRecord) forget(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tests, name)
}

// testText is the line a probe result shows next to its status: the model
// that answered, or what went wrong (and with which model, once the
// upstream answered), and the time it took.
func testText(res profiletest.ProbeResult) string {
	var parts []string
	add := func(s string) {
		if s != "" {
			parts = append(parts, s)
		}
	}
	switch {
	case res.Status == profiletest.StatusSkipped:
		add(res.SkippedReason)
	case !res.Status.IsFailure():
		if res.ModelEchoed != "" {
			add(res.ModelEchoed)
		} else {
			add(res.ModelSent)
		}
	default:
		add(res.Err)
		if res.HTTPStatus != 0 && res.ModelSent != "" {
			add("model " + res.ModelSent)
		}
	}
	if res.Latency > 0 && res.Status != profiletest.StatusSkipped {
		add(fmt.Sprintf("%d ms", res.Latency.Milliseconds()))
	}
	return strings.Join(parts, " · ")
}

// sessionsOn is the running sessions on each profile, from the session list.
func (s *Server) sessionsOn() map[string][]string {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	out := map[string][]string{}
	for _, sum := range s.hub.sessions {
		if sum.State != string(model.StateEnded) && sum.Profile != "" {
			out[sum.Profile] = append(out[sum.Profile], sum.ID)
		}
	}
	return out
}

func (s *Server) view(p profiles.Profile, def string, on map[string][]string) profileView {
	sessions := on[p.Name]
	if sessions == nil {
		sessions = []string{}
	}
	return profileView{SafeCatalogItem: p.SafeView(), IsDefault: p.Name == def, Sessions: sessions, LastTest: s.tests.get(p.Name)}
}

func writeStoreError(w http.ResponseWriter, e *profileapi.Error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.Status)
	body := map[string]any{"code": e.Kind, "message": e.Message}
	if len(e.Paths) > 0 {
		body["paths"] = e.Paths
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"error": body})
}

// decodeBody reads a JSON body of at most maxProfileBody into v; an empty
// body leaves v as it is when optional.
func decodeBody(w http.ResponseWriter, r *http.Request, v any, optional bool) bool {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxProfileBody))
	if err != nil {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "usage", fmt.Sprintf("request body exceeds %d bytes", maxProfileBody))
		return false
	}
	if optional && len(bytes.TrimSpace(data)) == 0 {
		return true
	}
	if err := json.Unmarshal(data, v); err != nil {
		writeAPIError(w, http.StatusBadRequest, "usage", "invalid request body: "+err.Error())
		return false
	}
	return true
}

// handleProfiles lists the profiles: safe views (no secrets), the default,
// and where the file is.
func (s *Server) handleProfiles(w http.ResponseWriter, r *http.Request) {
	f, err := s.profiles.Load()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal", sanitizeLoadError(err))
		return
	}
	out := map[string]any{"default": "", "path": s.profiles.Path(), "display_path": ui.DisplayDir(s.profiles.Path()), "profiles": []profileView{}}
	if f != nil {
		on := s.sessionsOn()
		items := make([]profileView, 0, len(f.Profiles))
		for name, p := range f.Profiles {
			p.Name = name
			items = append(items, s.view(p, f.Default, on))
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
		out["default"], out["profiles"] = f.Default, items
	}
	writeJSON(w, out)
}

// sanitizeLoadError words a profiles.json load failure without its path.
func sanitizeLoadError(err error) string {
	var perr *profiles.ParseErrors
	if errors.As(err, &perr) {
		return fmt.Sprintf("profiles.json invalid: %d errors", len(perr.Items))
	}
	if strings.HasPrefix(err.Error(), "parse profiles ") {
		return "profiles.json malformed"
	}
	return "profiles.json unreadable"
}

func (s *Server) handleGetProfile(w http.ResponseWriter, r *http.Request) {
	p, e := s.profiles.Get(r.PathValue("name"))
	if e != nil {
		writeStoreError(w, e)
		return
	}
	f, _ := s.profiles.Load()
	def := ""
	if f != nil {
		def = f.Default
	}
	v := s.view(p, def, s.sessionsOn())
	v.Unaliased = unmapped.Models(s.opts.Paths.StateDir, p.Name)
	writeJSON(w, v)
}

func (s *Server) handleAddProfile(w http.ResponseWriter, r *http.Request) {
	var req profileapi.AddRequest
	if !decodeBody(w, r, &req, false) {
		return
	}
	saved, e := s.profiles.Add(req)
	if e != nil {
		writeStoreError(w, e)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"profile": s.view(saved.Profile, saved.Default, nil), "default": saved.Default})
}

// applied is how re-applying an edited profile went for one session.
type applied struct {
	SessionID string `json:"session_id"`
	Result    string `json:"result"`
	Message   string `json:"message,omitempty"`
}

// handleEditProfile changes a profile and applies it to the sessions running
// on it.
func (s *Server) handleEditProfile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req profileapi.EditRequest
	if !decodeBody(w, r, &req, false) {
		return
	}
	if req.Name != "" && req.Name != name {
		writeAPIError(w, http.StatusBadRequest, "usage", "a profile cannot be renamed")
		return
	}
	req.Name = name
	saved, e := s.profiles.Edit(req)
	if e != nil {
		writeStoreError(w, e)
		return
	}
	s.tests.forget(name)
	on := s.sessionsOn()
	writeJSON(w, map[string]any{
		"profile": s.view(saved.Profile, saved.Default, on),
		"default": saved.Default,
		"applied": s.applyProfile(r.Context(), name, on[name]),
	})
}

// applyProfile switches each session in ids to profile name again, so it
// picks up the edit.
func (s *Server) applyProfile(ctx context.Context, name string, ids []string) []applied {
	discovered, _ := discovery.Scan(s.opts.Paths)
	found := map[string]discovery.Session{}
	for _, ds := range discovered {
		found[ds.Manifest.SessionID] = ds
	}
	out := []applied{}
	for _, id := range ids {
		a := applied{SessionID: id}
		var outcome struct {
			Result  string `json:"result"`
			Message string `json:"message"`
		}
		ds, there := found[id]
		switch {
		case !there || ds.State == discovery.Reclaimable:
			a.Result, a.Message = "unreachable", "the session is no longer running"
		case ds.State != discovery.Active:
			// It may still be running: say why it was not reached.
			a.Result, a.Message = "unreachable", ds.Err().Error()
		default:
			if err := postJSON(ctx, ds.Manifest.ControlSocket, "/api/v1/profile", map[string]string{"name": name}, &outcome); err != nil {
				a.Result, a.Message = "unreachable", err.Error()
			} else {
				a.Result, a.Message = outcome.Result, outcome.Message
			}
		}
		out = append(out, a)
	}
	return out
}

func postJSON(ctx context.Context, socket, path string, in, out any) error {
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: control.UnixTransport(socket), Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// handleRemoveProfile deletes a profile. The body must repeat its name. The
// sessions running on it keep it until they end.
func (s *Server) handleRemoveProfile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req struct {
		ConfirmName string `json:"confirm_name"`
	}
	if !decodeBody(w, r, &req, false) {
		return
	}
	sessions := s.sessionsOn()[name]
	if sessions == nil {
		sessions = []string{}
	}
	removed, e := s.profiles.Remove(name, req.ConfirmName)
	if e != nil {
		writeStoreError(w, e)
		return
	}
	s.tests.forget(name)
	writeJSON(w, map[string]any{"removed": name, "default": removed.Default, "remaining": removed.Remaining, "sessions": sessions})
}

func (s *Server) handleSetDefaultProfile(w http.ResponseWriter, r *http.Request) {
	def, e := s.profiles.SetDefault(r.PathValue("name"))
	if e != nil {
		writeStoreError(w, e)
		return
	}
	writeJSON(w, map[string]string{"default": def})
}

// handleTestProfile sends the profile one small model request and records
// the result as its last test.
func (s *Server) handleTestProfile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	p, err := s.profiles.ProfileForTest(name, s.opts.Getenv)
	if err != nil {
		status, msg := profileapi.TestErrorStatus(err)
		code := "internal"
		if status == http.StatusNotFound {
			code = "not_found"
		}
		writeAPIError(w, status, code, msg)
		return
	}
	env, _, ok := probeEnv(w, p.Egress)
	if !ok {
		return
	}
	res := probeProfile(p, profiletest.ProbeOptions{Timeout: 15 * time.Second, Env: env})
	data, err := profiletest.MarshalResult(res)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal", "marshal result")
		return
	}
	t := lastTest{At: time.Now().UTC(), Status: res.Status.String(), Text: testText(res), Result: data}
	s.tests.set(name, t)
	writeJSON(w, t)
}

// probeProfile and probeEgress run the probes; seams for tests.
var (
	probeProfile = profiletest.Probe
	probeEgress  = profiletest.ProbeEgress
)

// handleTestEgress reports where the profile's traffic exits. The body may
// carry an egress to test instead of the saved one (a form not saved yet).
func (s *Server) handleTestEgress(w http.ResponseWriter, r *http.Request) {
	s.testEgress(w, r, r.PathValue("name"))
}

// handleTestDraftEgress tests an egress that belongs to no saved profile
// yet: a new profile's form. The body must carry it.
func (s *Server) handleTestDraftEgress(w http.ResponseWriter, r *http.Request) {
	s.testEgress(w, r, "")
}

func (s *Server) testEgress(w http.ResponseWriter, r *http.Request, name string) {
	var req struct {
		Egress *profiles.EgressSpec `json:"egress"`
	}
	if !decodeBody(w, r, &req, true) {
		return
	}
	if name == "" && req.Egress == nil {
		writeAPIError(w, http.StatusBadRequest, "usage", "egress is required")
		return
	}
	p := profiles.Profile{Name: name}
	if name != "" && name != profiles.InheritEnv {
		saved, e := s.profiles.Get(name)
		if e != nil {
			writeStoreError(w, e)
			return
		}
		p = saved
	}
	if req.Egress != nil {
		if err := profiles.ValidateEgressSpec(*req.Egress); err != nil {
			writeAPIError(w, http.StatusUnprocessableEntity, "validation_error", err.Error())
			return
		}
		p.Egress = *req.Egress
	}
	env, fromSettings, ok := probeEnv(w, p.Egress)
	if !ok {
		return
	}
	writeJSON(w, probeEgress(p, profiletest.EgressProbeOptions{Timeout: 5 * time.Second, Env: env, EnvFromSettings: fromSettings}))
}

// probeEnv is what a test of an inherit egress resolves its proxy against:
// this process's env with the proxy from the user's Claude settings, as a
// session sees it. Other egress modes don't read the env (nil env). ok is
// false once it has answered with the settings error.
func probeEnv(w http.ResponseWriter, eg profiles.EgressSpec) (env map[string]string, fromSettings, ok bool) {
	if mode := strings.ToLower(strings.TrimSpace(eg.Mode)); mode != "" && mode != "inherit" {
		return nil, false, true
	}
	env, fromSettings, err := profiletest.ClaudeSettingsEnv(os.Environ())
	if err != nil {
		writeAPIError(w, http.StatusUnprocessableEntity, "claude_settings", "read Claude settings: "+err.Error())
		return nil, false, false
	}
	return env, fromSettings, true
}
