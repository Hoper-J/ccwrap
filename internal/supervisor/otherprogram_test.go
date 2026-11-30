package supervisor

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Hoper-J/ccwrap/internal/control"
	"github.com/Hoper-J/ccwrap/internal/model"
	"github.com/Hoper-J/ccwrap/internal/testutil"
	"github.com/Hoper-J/ccwrap/internal/tlsfp"
	"github.com/Hoper-J/ccwrap/internal/ui"
)

// TestMain keeps the suite off the real Anthropic API. A request that leaves
// a session's route for the public API host — another program's request, or
// an API-host request in a session with no route — lands on a local tripwire
// instead, and the run fails if anything reached it. A test that means to
// look at such a request stands in its own origin (standInPublicAPI).
func TestMain(m *testing.M) {
	var mu sync.Mutex
	var reached []string
	tripwire := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reached = append(reached, fmt.Sprintf("%s %s (User-Agent %q)", r.Method, r.URL.RequestURI(), r.Header.Get("User-Agent")))
		mu.Unlock()
		http.Error(w, "test tripwire: this request left the session's route for the public Anthropic API", http.StatusTeapot)
	}))
	target, _ := url.Parse(tripwire.URL)
	testHookPublicAnthropic = func(host string) *url.URL {
		if isAnthropicAPIHost(host) {
			return cloneURL(target)
		}
		return nil
	}
	code := m.Run()
	tripwire.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(reached) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %d request(s) left a session's route for the public Anthropic API unannounced:\n  %s\n", len(reached), strings.Join(reached, "\n  "))
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// seenRequest is one request an origin received.
type seenRequest struct {
	Method, URI, Body string
	Header            http.Header
}

// recordingOrigin is an HTTP origin that keeps what it received and answers
// with status and a JSON body naming itself.
type recordingOrigin struct {
	*httptest.Server
	mu     sync.Mutex
	seen   []seenRequest
	status int
}

func newRecordingOrigin(t *testing.T, name string) *recordingOrigin {
	t.Helper()
	o := &recordingOrigin{status: http.StatusOK}
	o.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		o.mu.Lock()
		o.seen = append(o.seen, seenRequest{Method: r.Method, URI: r.URL.RequestURI(), Body: string(body), Header: r.Header.Clone()})
		status := o.status
		o.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status >= 400 {
			fmt.Fprintf(w, `{"type":"error","error":{"type":"authentication_error","message":"refused by %s"}}`, name)
			return
		}
		fmt.Fprintf(w, `{"origin":%q}`, name)
	}))
	t.Cleanup(o.Close)
	return o
}

func (o *recordingOrigin) requests() []seenRequest {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]seenRequest(nil), o.seen...)
}

func (o *recordingOrigin) answer(status int) {
	o.mu.Lock()
	o.status = status
	o.mu.Unlock()
}

// only returns the single request the origin received.
func (o *recordingOrigin) only(t *testing.T, what string) seenRequest {
	t.Helper()
	reqs := o.requests()
	if len(reqs) != 1 {
		t.Fatalf("%s: origin received %d request(s), want 1: %+v", what, len(reqs), reqs)
	}
	return reqs[0]
}

// standInPublicAPI makes origin the public Anthropic API for the test.
func standInPublicAPI(t *testing.T, origin *recordingOrigin) {
	t.Helper()
	prev := testHookPublicAnthropic
	target, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	testHookPublicAnthropic = func(host string) *url.URL {
		if isAnthropicAPIHost(host) {
			return cloneURL(target)
		}
		return nil
	}
	t.Cleanup(func() { testHookPublicAnthropic = prev })
}

const (
	testPlaceholder = "ccwrap-placeholder-gateway-0a1b2c3d"
	claudeCodeUA    = "claude-cli/2.1.321 (external, cli)"
	messagesBody    = `{"model":"claude-sonnet-4-6","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
)

// otherProgramFixture is a session on a third-party route — a gateway with
// ccwrap's own key, a model alias and an upstream header — plus an origin
// standing in for api.anthropic.com, and a client that goes through the
// session proxy the way a command Claude Code runs does.
type otherProgramFixture struct {
	client  *control.Client
	sess    *model.Session
	gateway *recordingOrigin
	public  *recordingOrigin
	hc      *http.Client
}

// newOtherProgramFixture launches the session with placeholder as Claude
// Code's credential; "" is a session launched on Claude Code's own login.
func newOtherProgramFixture(t *testing.T, placeholder string) *otherProgramFixture {
	t.Helper()
	fx := &otherProgramFixture{gateway: newRecordingOrigin(t, "gateway"), public: newRecordingOrigin(t, "anthropic")}
	standInPublicAPI(t, fx.public)

	paths := testutil.ShortAppPaths(t, "o.sock")
	var lc *LaunchContext
	if placeholder != "" {
		lc = &LaunchContext{AuthPlaceholder: placeholder}
	}
	srv, err := New(paths, 0, lc)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = srv.Run(ctx) }()
	fx.client = control.NewClient(paths.SocketPath)
	waitForSupervisor(t, fx.client)
	fx.sess, err = fx.client.CreateSession(context.Background(), model.SessionCreateRequest{LauncherPID: os.Getpid(), Name: "other-program"})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.client.SetRoute(context.Background(), fx.sess.ID, model.SessionRouteRequest{
		APIBaseURL:        fx.gateway.URL,
		RouteClass:        model.RouteClassThirdPartyHidden,
		RouteSource:       model.RouteSourceExplicit,
		AuthMode:          model.AuthModeOverrideXAPIKey,
		AuthSource:        model.AuthSourceAnthropicAPIKey,
		ExactUpstreamHost: mustParse(t, fx.gateway.URL).Hostname(),
		ExactUpstreamBase: fx.gateway.URL,
		FailPolicy:        model.FailClosed,
		OverrideAuth: &model.AuthOverride{
			Mode: model.AuthModeOverrideXAPIKey, Source: model.AuthSourceAnthropicAPIKey,
			HeaderName: "X-API-Key", HeaderValue: "gateway-key",
		},
		ModelAlias: model.ModelAliasConfig{
			Mode: model.ModelAliasRewrite, Strict: true, Source: "test",
			Forward: map[string]string{"claude-sonnet-4-6": "gateway/sonnet"},
		},
		UpstreamHeaders:       map[string]string{"X-Gateway-Tenant": "team-a"},
		ActiveProfileName:     "gateway",
		ActiveProfileProvider: "Gateway",
	}); err != nil {
		t.Fatal(err)
	}

	pool := x509.NewCertPool()
	pem, err := os.ReadFile(paths.CABundlePath)
	if err != nil || !pool.AppendCertsFromPEM(pem) {
		t.Fatalf("load ccwrap CA: %v", err)
	}
	tr := &http.Transport{
		Proxy:           http.ProxyURL(mustParse(t, "http://"+fx.sess.ProxyListenAddr)),
		TLSClientConfig: &tls.Config{RootCAs: pool},
	}
	t.Cleanup(tr.CloseIdleConnections)
	fx.hc = &http.Client{Transport: tr}
	return fx
}

// send makes one request through the session proxy and returns the status
// and body. Headers are name, value pairs.
func (fx *otherProgramFixture) send(t *testing.T, method, rawURL, body string, headers ...string) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := fx.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// record waits for the session's record of a request on path.
func (fx *otherProgramFixture) record(t *testing.T, path string) model.RequestRecord {
	t.Helper()
	var found model.RequestRecord
	waitForRequestRecord(t, fx.client, fx.sess.ID, "request on "+path, func(rec model.RequestRecord) bool {
		if strings.HasPrefix(rec.Path, path) {
			found = rec
			return true
		}
		return false
	})
	return found
}

func (fx *otherProgramFixture) session(t *testing.T) *model.Session {
	t.Helper()
	s, err := fx.client.GetSession(context.Background(), fx.sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestOtherProgramRequestRule(t *testing.T) {
	const api = "api.anthropic.com"
	type tc struct {
		name        string
		placeholder string
		host, path  string
		headers     []string
		want        bool
	}
	bearer := func(v string) string { return "Bearer " + v }
	cases := []tc{
		// A session that gave Claude Code a placeholder: any other credential
		// on an API host is another program's, whatever the path.
		{"own x-api-key", testPlaceholder, api, "/v1/messages", []string{"X-Api-Key", "sk-own", "User-Agent", "curl/8.7.1"}, true},
		{"own bearer", testPlaceholder, api, "/v1/messages", []string{"Authorization", bearer("sk-own")}, true},
		{"own basic auth", testPlaceholder, api, "/v1/messages", []string{"Authorization", "Basic dXNlcjpwYXNz"}, true},
		{"own key next to the inherited placeholder", testPlaceholder, api, "/v1/messages", []string{"X-Api-Key", "sk-own", "Authorization", bearer(testPlaceholder)}, true},
		{"own key on a side path", testPlaceholder, api, "/v1/files", []string{"X-Api-Key", "sk-own"}, true},
		{"own key on the staging API host", testPlaceholder, "api-staging.anthropic.com", "/v1/messages", []string{"X-Api-Key", "sk-own"}, true},
		{"placeholder only", testPlaceholder, api, "/v1/messages", []string{"Authorization", bearer(testPlaceholder)}, false},
		{"placeholder in lower-case bearer", testPlaceholder, api, "/v1/messages", []string{"Authorization", "bearer " + testPlaceholder}, false},
		{"placeholder as x-api-key", testPlaceholder, api, "/v1/messages", []string{"X-Api-Key", testPlaceholder}, false},
		{"no credential", testPlaceholder, api, "/v1/messages", []string{"User-Agent", "curl/8.7.1"}, false},
		{"empty credential headers", testPlaceholder, api, "/v1/messages", []string{"X-Api-Key", "", "Authorization", "Bearer "}, false},
		{"own credential, Claude Code's API User-Agent", testPlaceholder, api, "/v1/messages", []string{"X-Api-Key", "sk-own", "User-Agent", claudeCodeUA}, false},
		{"own credential, Claude Code's other User-Agent", testPlaceholder, api, "/v1/messages", []string{"X-Api-Key", "sk-own", "User-Agent", "claude-code/2.1.321"}, false},
		{"own credential, Claude Code's session id", testPlaceholder, api, "/v1/messages", []string{"X-Api-Key", "sk-own", ui.ClaudeSessionHeader, "6f1c2b9e-1111-4222-8333-944455556666"}, false},
		{"own key on a non-API Anthropic host", testPlaceholder, "mcp-proxy.anthropic.com", "/v1/messages", []string{"X-Api-Key", "sk-own"}, false},
		{"own key on another host", testPlaceholder, "gateway.example", "/v1/messages", []string{"X-Api-Key", "sk-own"}, false},

		// A session on Claude Code's own login: only the Messages API is
		// judged, where Claude Code always names itself.
		{"no placeholder: own key on /v1/messages", "", api, "/v1/messages", []string{"X-Api-Key", "sk-own"}, true},
		{"no placeholder: /v1/messages/count_tokens", "", api, "/v1/messages/count_tokens", []string{"X-Api-Key", "sk-own"}, true},
		{"no placeholder: /v1/messages/batches/id", "", api, "/v1/messages/batches/msgbatch_1", []string{"Authorization", bearer("sk-own")}, true},
		{"no placeholder: trailing slash", "", api, "/v1/messages/", []string{"X-Api-Key", "sk-own"}, true},
		{"no placeholder: Claude Code's login on a side path", "", api, "/api/oauth/profile", []string{"Authorization", bearer("sk-ant-oat01-login")}, false},
		{"no placeholder: /v1/models", "", api, "/v1/models", []string{"X-Api-Key", "sk-own"}, false},
		{"no placeholder: a path that only starts like it", "", api, "/v1/messagesx", []string{"X-Api-Key", "sk-own"}, false},
		{"no placeholder: Claude Code's login on /v1/messages", "", api, "/v1/messages", []string{"Authorization", bearer("sk-ant-oat01-login"), "User-Agent", claudeCodeUA}, false},
		{"no placeholder: no credential", "", api, "/v1/messages", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sp := &sessionProxy{session: &sessionState{authPlaceholder: c.placeholder}}
			req := httptest.NewRequest(http.MethodPost, "https://"+c.host+c.path+"?beta=true", nil)
			for i := 0; i+1 < len(c.headers); i += 2 {
				req.Header.Set(c.headers[i], c.headers[i+1])
			}
			if got := sp.otherProgramRequest(req, c.host); got != c.want {
				t.Fatalf("otherProgramRequest = %v, want %v", got, c.want)
			}
		})
	}
}

func TestStripPlaceholderCredential(t *testing.T) {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+testPlaceholder)
	h.Set("X-Api-Key", "sk-own")
	h.Set("Anthropic-Version", "2023-06-01")
	stripPlaceholderCredential(h, testPlaceholder)
	if _, ok := h["Authorization"]; ok {
		t.Errorf("the placeholder Authorization must go: %v", h)
	}
	if h.Get("X-Api-Key") != "sk-own" || h.Get("Anthropic-Version") != "2023-06-01" {
		t.Errorf("the program's own headers must stay: %v", h)
	}

	h = http.Header{}
	h.Set("Authorization", "Bearer sk-own")
	h.Set("X-Api-Key", testPlaceholder)
	stripPlaceholderCredential(h, testPlaceholder)
	if _, ok := h["X-Api-Key"]; ok || h.Get("Authorization") != "Bearer sk-own" {
		t.Errorf("only the header holding the placeholder goes: %v", h)
	}

	h = http.Header{}
	h.Set("Authorization", "Bearer sk-own")
	stripPlaceholderCredential(h, "")
	if h.Get("Authorization") != "Bearer sk-own" {
		t.Errorf("a session without a placeholder strips nothing: %v", h)
	}
}

// A program with its own Anthropic key reaches Anthropic with that key and
// the request it wrote: not the gateway, not ccwrap's key, not the aliased
// model, not the gateway's headers.
func TestOtherProgramRequestGoesToAnthropicAsItCame(t *testing.T) {
	fx := newOtherProgramFixture(t, testPlaceholder)
	status, body := fx.send(t, http.MethodPost, "https://api.anthropic.com/v1/messages?x=1", messagesBody,
		"X-Api-Key", "sk-own", "Anthropic-Version", "2023-06-01")
	if status != http.StatusOK || !strings.Contains(body, `"anthropic"`) {
		t.Fatalf("the answer must come from Anthropic: %d %s", status, body)
	}
	if n := len(fx.gateway.requests()); n != 0 {
		t.Fatalf("the gateway must not see another program's request, saw %d", n)
	}
	got := fx.public.only(t, "own key")
	if got.URI != "/v1/messages?x=1" || got.Body != messagesBody {
		t.Errorf("request changed on the way: %s %s", got.URI, got.Body)
	}
	if got.Header.Get("X-Api-Key") != "sk-own" || got.Header.Get("Anthropic-Version") != "2023-06-01" {
		t.Errorf("the program's headers must arrive as sent: %v", got.Header)
	}
	if got.Header.Get("X-Gateway-Tenant") != "" || got.Header.Get("Authorization") != "" {
		t.Errorf("nothing of the session's route may be added: %v", got.Header)
	}

	rec := fx.record(t, "/v1/messages")
	if !rec.OtherProgram || recordClass(rec) != "other-program" {
		t.Errorf("record must be marked as another program's: other_program=%v class=%s", rec.OtherProgram, recordClass(rec))
	}
	if rec.ActualUpstreamHost != "api.anthropic.com" || rec.ActiveProfileName != "" || rec.Model != "" || rec.UpstreamModel != "" {
		t.Errorf("record must not be attributed to the route: %+v", rec)
	}
	if rec.ModelRequest() {
		t.Errorf("another program's request is not one of the session's model requests")
	}
}

// What an Anthropic SDK sends from a command that inherited the placeholder
// (older Claude Code versions pass it on): the program's key and the
// placeholder as a bearer. The placeholder is ccwrap's, so it is dropped.
func TestOtherProgramRequestLosesTheInheritedPlaceholder(t *testing.T) {
	fx := newOtherProgramFixture(t, testPlaceholder)
	fx.send(t, http.MethodPost, "https://api.anthropic.com/v1/messages", messagesBody,
		"X-Api-Key", "sk-own", "Authorization", "Bearer "+testPlaceholder)
	got := fx.public.only(t, "own key next to the placeholder")
	if got.Header.Get("X-Api-Key") != "sk-own" {
		t.Errorf("the program's key must arrive: %v", got.Header)
	}
	if v, ok := got.Header["Authorization"]; ok {
		t.Errorf("the placeholder must not reach Anthropic: %v", v)
	}
	rec := fx.record(t, "/v1/messages")
	if rec.UpstreamHeaders == nil || len(rec.UpstreamHeaders.Changes) != 1 ||
		rec.UpstreamHeaders.Changes[0] != (model.HeaderChange{Name: "Authorization", Action: model.HeaderStripped}) {
		t.Errorf("the record must say the placeholder was stripped and nothing else changed: %+v", rec.UpstreamHeaders)
	}
}

// Requests that are the session's keep the session's route: Claude Code's
// placeholder, no credential at all, and anything that names itself Claude
// Code whatever credential it carries.
func TestSessionRequestsKeepTheRoute(t *testing.T) {
	cases := []struct {
		name    string
		headers []string
	}{
		{"placeholder", []string{"Authorization", "Bearer " + testPlaceholder}},
		{"no credential", nil},
		{"Claude Code with another credential", []string{"Authorization", "Bearer sk-ant-oat01-login", "User-Agent", claudeCodeUA}},
		{"Claude Code's session id with another credential", []string{"X-Api-Key", "sk-own", ui.ClaudeSessionHeader, "6f1c2b9e-1111-4222-8333-944455556666"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newOtherProgramFixture(t, testPlaceholder)
			status, body := fx.send(t, http.MethodPost, "https://api.anthropic.com/v1/messages", messagesBody, c.headers...)
			if status != http.StatusOK || !strings.Contains(body, `"gateway"`) {
				t.Fatalf("the answer must come from the gateway: %d %s", status, body)
			}
			if n := len(fx.public.requests()); n != 0 {
				t.Fatalf("Anthropic must not see the session's request, saw %d", n)
			}
			got := fx.gateway.only(t, c.name)
			if got.Header.Get("X-Api-Key") != "gateway-key" || got.Header.Get("Authorization") != "" {
				t.Errorf("the gateway must get ccwrap's key and no other credential: %v", got.Header)
			}
			if got.Header.Get("X-Gateway-Tenant") != "team-a" || !strings.Contains(got.Body, `"gateway/sonnet"`) {
				t.Errorf("the route's header and model alias must apply: %v %s", got.Header, got.Body)
			}
			rec := fx.record(t, "/v1/messages")
			if rec.OtherProgram || recordClass(rec) != "forwarded-api" || rec.ActiveProfileName != "gateway" {
				t.Errorf("record must be the session's: %+v", rec)
			}
		})
	}
}

// In a session with a placeholder every API path is judged: a program's own
// key on a path ccwrap otherwise answers itself goes to Anthropic, while the
// same path without a credential keeps its synthetic answer.
func TestOtherProgramRequestOnASyntheticPath(t *testing.T) {
	fx := newOtherProgramFixture(t, testPlaceholder)
	status, body := fx.send(t, http.MethodGet, "https://api.anthropic.com/v1/models", "", "X-Api-Key", "sk-own")
	if status != http.StatusOK || !strings.Contains(body, `"anthropic"`) {
		t.Fatalf("a program's own /v1/models must be answered by Anthropic: %d %s", status, body)
	}
	if got := fx.public.only(t, "own /v1/models"); got.URI != "/v1/models" || got.Header.Get("X-Api-Key") != "sk-own" {
		t.Errorf("unexpected request at Anthropic: %+v", got)
	}

	status, body = fx.send(t, http.MethodGet, "https://api.anthropic.com/v1/models", "")
	if status != http.StatusOK || !strings.Contains(body, `"claude-sonnet-4-6"`) {
		t.Fatalf("/v1/models without a credential keeps the synthetic list: %d %s", status, body)
	}
	if n := len(fx.public.requests()); n != 1 {
		t.Fatalf("the synthetic answer must not reach Anthropic, saw %d requests", n)
	}
	if n := len(fx.gateway.requests()); n != 0 {
		t.Fatalf("the gateway must see neither, saw %d", n)
	}
}

// A session launched on Claude Code's own login has no placeholder to tell
// Claude Code by. The Messages API is still judged; Claude Code's side
// requests, which carry its login without its User-Agent, are left alone.
func TestOtherProgramRuleWithoutAPlaceholder(t *testing.T) {
	fx := newOtherProgramFixture(t, "")

	status, body := fx.send(t, http.MethodPost, "https://api.anthropic.com/v1/messages", messagesBody, "X-Api-Key", "sk-own")
	if status != http.StatusOK || !strings.Contains(body, `"anthropic"`) {
		t.Fatalf("a program's own /v1/messages must go to Anthropic: %d %s", status, body)
	}
	if got := fx.public.only(t, "own /v1/messages"); got.Header.Get("X-Api-Key") != "sk-own" || got.Body != messagesBody {
		t.Errorf("unexpected request at Anthropic: %+v", got)
	}

	// Claude Code's login, sent the way its side requests send it: answered
	// as before (a third-party route answers this path itself).
	status, _ = fx.send(t, http.MethodGet, "https://api.anthropic.com/api/oauth/profile", "", "Authorization", "Bearer sk-ant-oat01-login")
	if status != http.StatusNoContent {
		t.Fatalf("a side request keeps the route's synthetic answer, got %d", status)
	}

	// Claude Code's own model request: its login is replaced by the gateway's key.
	status, body = fx.send(t, http.MethodPost, "https://api.anthropic.com/v1/messages", messagesBody,
		"Authorization", "Bearer sk-ant-oat01-login", "User-Agent", claudeCodeUA)
	if status != http.StatusOK || !strings.Contains(body, `"gateway"`) {
		t.Fatalf("Claude Code's /v1/messages must go to the gateway: %d %s", status, body)
	}
	if got := fx.gateway.only(t, "Claude Code's /v1/messages"); got.Header.Get("X-Api-Key") != "gateway-key" || got.Header.Get("Authorization") != "" {
		t.Errorf("the gateway must get ccwrap's key only: %v", got.Header)
	}
	if n := len(fx.public.requests()); n != 1 {
		t.Fatalf("Anthropic must have seen only the program's request, saw %d", n)
	}
}

// The plain-HTTP proxy path applies the same rule.
func TestOtherProgramRequestOverPlainHTTP(t *testing.T) {
	fx := newOtherProgramFixture(t, testPlaceholder)
	status, body := fx.send(t, http.MethodPost, "http://api.anthropic.com/v1/messages", messagesBody, "X-Api-Key", "sk-own")
	if status != http.StatusOK || !strings.Contains(body, `"anthropic"`) {
		t.Fatalf("the answer must come from Anthropic: %d %s", status, body)
	}
	if got := fx.public.only(t, "plain HTTP"); got.URI != "/v1/messages" || got.Header.Get("X-Api-Key") != "sk-own" || got.Body != messagesBody {
		t.Errorf("unexpected request at Anthropic: %+v", got)
	}
	if n := len(fx.gateway.requests()); n != 0 {
		t.Fatalf("the gateway must not see it, saw %d", n)
	}
	if rec := fx.record(t, "/v1/messages"); !rec.OtherProgram {
		t.Errorf("record must be marked as another program's: %+v", rec)
	}

	// Claude Code's placeholder on the same path still takes the route.
	status, body = fx.send(t, http.MethodPost, "http://api.anthropic.com/v1/messages", messagesBody, "Authorization", "Bearer "+testPlaceholder)
	if status != http.StatusOK || !strings.Contains(body, `"gateway"`) {
		t.Fatalf("the session's request must go to the gateway: %d %s", status, body)
	}
}

// The session's Health, issues, failure count and error list are about
// Claude Code's requests: another program's failure opens nothing, and its
// success does not close what Claude Code's failures opened.
func TestOtherProgramRequestsStayOutOfSessionHealth(t *testing.T) {
	fx := newOtherProgramFixture(t, testPlaceholder)

	fx.public.answer(http.StatusUnauthorized)
	if status, _ := fx.send(t, http.MethodPost, "https://api.anthropic.com/v1/messages", messagesBody, "X-Api-Key", "sk-own"); status != http.StatusUnauthorized {
		t.Fatalf("the program must get Anthropic's own answer, got %d", status)
	}
	rec := fx.record(t, "/v1/messages")
	if rec.Failure == nil || rec.Failure.Source != "upstream" || !strings.Contains(rec.Failure.Message, "refused by anthropic") {
		t.Fatalf("the record must keep what Anthropic said: %+v", rec.Failure)
	}
	if rec.Failure.Hint != "" {
		t.Errorf("ccwrap's hints are about the session's route, not another program's request: %q", rec.Failure.Hint)
	}
	s := fx.session(t)
	if s.Health != model.HealthOK || len(s.Issues) != 0 || s.RecentFailedCount != 0 || s.RecentErrorCount != 0 {
		t.Fatalf("another program's failure must not touch the session: health=%s issues=%+v failed=%d errors=%d", s.Health, s.Issues, s.RecentFailedCount, s.RecentErrorCount)
	}

	// Claude Code's request is refused by the gateway: that is the session's.
	fx.gateway.answer(http.StatusUnauthorized)
	fx.send(t, http.MethodPost, "https://api.anthropic.com/v1/messages", messagesBody, "Authorization", "Bearer "+testPlaceholder, "User-Agent", claudeCodeUA)
	waitForRequestRecord(t, fx.client, fx.sess.ID, "Claude Code's refused request", func(rec model.RequestRecord) bool {
		return !rec.OtherProgram && rec.StatusCode == http.StatusUnauthorized
	})
	s = fx.session(t)
	if s.RecentFailedCount != 1 || len(s.Issues) != 1 || s.Issues[0].ID != model.IssueCredentialsRejected || s.Issues[0].State != "open" {
		t.Fatalf("Claude Code's failure must open the issue: failed=%d issues=%+v", s.RecentFailedCount, s.Issues)
	}

	// The other program now succeeds; the session's issue stays open.
	fx.public.answer(http.StatusOK)
	if status, _ := fx.send(t, http.MethodPost, "https://api.anthropic.com/v1/messages?ok=1", messagesBody, "X-Api-Key", "sk-own"); status != http.StatusOK {
		t.Fatalf("the program's request must succeed, got %d", status)
	}
	waitForRequestRecord(t, fx.client, fx.sess.ID, "the program's successful request", func(rec model.RequestRecord) bool {
		return rec.OtherProgram && rec.StatusCode == http.StatusOK
	})
	s = fx.session(t)
	if len(s.Issues) != 1 || s.Issues[0].State != "open" || s.RecentFailedCount != 1 {
		t.Fatalf("another program's success must not resolve the session's issue: failed=%d issues=%+v", s.RecentFailedCount, s.Issues)
	}
}

// When ccwrap cannot reach Anthropic for another program's request, the row
// says why it answered 502; the session's errors and issues are not about it.
func TestOtherProgramRequestWhenAnthropicIsUnreachable(t *testing.T) {
	fx := newOtherProgramFixture(t, testPlaceholder)
	dead := mustParse(t, "http://"+deadAddr(t))
	prev := testHookPublicAnthropic
	testHookPublicAnthropic = func(string) *url.URL { return cloneURL(dead) }
	t.Cleanup(func() { testHookPublicAnthropic = prev })

	if status, _ := fx.send(t, http.MethodPost, "https://api.anthropic.com/v1/messages", messagesBody, "X-Api-Key", "sk-own"); status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", status)
	}
	rec := fx.record(t, "/v1/messages")
	if !rec.OtherProgram || rec.Failure == nil || rec.Failure.Source != "ccwrap" || rec.Failure.Message == "" || rec.Failure.Hint != carriedFailureHint {
		t.Fatalf("the row must say why ccwrap answered 502: %+v", rec.Failure)
	}
	s := fx.session(t)
	if s.Health != model.HealthOK || len(s.Issues) != 0 || s.RecentFailedCount != 0 || s.RecentErrorCount != 0 {
		t.Fatalf("it must not touch the session: health=%s issues=%+v failed=%d errors=%d", s.Health, s.Issues, s.RecentFailedCount, s.RecentErrorCount)
	}
	if n := len(fx.gateway.requests()); n != 0 {
		t.Fatalf("the gateway must not see it, saw %d", n)
	}
}

// Over native TLS another program's request goes upstream on its own
// connection's ClientHello, and its shape is not counted as one of Claude
// Code's stacks: no paths, no requests, never the main one.
func TestOtherProgramRequestIsNotAClaudeCodeStack(t *testing.T) {
	prev := testHookPublicAnthropic
	testHookPublicAnthropic = nil // the origin below is api.anthropic.com, reached through the session's egress
	t.Cleanup(func() { testHookPublicAnthropic = prev })
	origin := startShapeOrigin(t)
	proxy := startConnectProxy(t, origin.addr)
	pool := x509.NewCertPool()
	pool.AddCert(origin.ca)
	nativeRootsForTest = pool
	t.Cleanup(func() { nativeRootsForTest = nil })
	proxyURL := "http://" + proxy.addr
	paths, sess := routedSessionPaths(t, model.SessionRouteRequest{
		APIBaseURL: "https://api.anthropic.com", ExactUpstreamHost: "api.anthropic.com", ExactUpstreamBase: "https://api.anthropic.com",
		RouteClass: model.RouteClassFirstParty, RouteSource: model.RouteSourceExplicit,
		AuthMode: model.AuthModePassthrough, AuthSource: model.AuthSourceNone,
		Egress:     model.EgressConfig{Mode: "explicit", HTTPProxy: proxyURL, HTTPSProxy: proxyURL, Source: "test", Summary: proxyURL},
		FailPolicy: model.FailClosed, NativeTLS: true,
	})
	claude := shapedClaudeClient(t, paths.CABundlePath, sess, alpnShape)
	program := shapedClaudeClient(t, paths.CABundlePath, sess, plainShape)
	if code := claude(claudeHead("/v1/messages?beta=true", "2"), "{}"); code != http.StatusOK {
		t.Fatalf("Claude Code's request: status %d", code)
	}
	programHead := rawHead("POST /v1/messages HTTP/1.1", "Host: api.anthropic.com", "User-Agent: curl/8.7.1", "x-api-key: sk-own", "Content-Length: 2", "Connection: keep-alive")
	if code := program(programHead, "{}"); code != http.StatusOK {
		t.Fatalf("the program's request: status %d", code)
	}

	resp := apiGetRaw(t, paths.SocketPath, "/api/v1/native-tls")
	defer resp.Body.Close()
	var info struct {
		Stacks []struct {
			Key      string   `json:"key"`
			Main     bool     `json:"main"`
			Paths    []string `json:"paths"`
			Requests int      `json:"requests"`
		} `json:"stacks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	if len(info.Stacks) != 2 || !info.Stacks[0].Main || info.Stacks[0].Requests != 1 || strings.Join(info.Stacks[0].Paths, ",") != "/v1/messages" {
		t.Fatalf("Claude Code's stack must lead with its one request: %+v", info.Stacks)
	}
	if other := info.Stacks[1]; other.Main || other.Requests != 0 || len(other.Paths) != 0 {
		t.Fatalf("the program's shape must carry nothing of the session's: %+v", other)
	}

	// Both requests reached the origin, each over its own connection's shape.
	shapes := map[string]bool{}
	served := 0
	for _, c := range origin.snapshot() {
		if len(c.paths) == 0 {
			continue
		}
		fp, err := tlsfp.Compute(c.hello)
		if err != nil {
			t.Fatal(err)
		}
		shapes[helloShapeKey(fp)] = true
		served += len(c.paths)
	}
	if served != 2 || len(shapes) != 2 || !shapes[info.Stacks[0].Key] || !shapes[info.Stacks[1].Key] {
		t.Fatalf("origin served %d request(s) over shapes %v, want one per stack %+v", served, shapes, info.Stacks)
	}
}
