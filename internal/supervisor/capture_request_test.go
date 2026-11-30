package supervisor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hoper-J/ccwrap/internal/control"
	"github.com/Hoper-J/ccwrap/internal/model"
)

// Capturing a request body means reading all of it before any of it goes
// upstream. These tests pin where that stops: a body is captured only when it
// declares its length and stays within requestBodyCapBytes; any other body is
// forwarded exactly as it would be with capture off. The requests here go to
// the API host over plain HTTP, so they are on the session's route, where
// capture applies; the route leads to the test's upstream.

// bodySink is an upstream that keeps the body of each request by path.
type bodySink struct {
	*httptest.Server
	mu     sync.Mutex
	bodies map[string]string
}

func newBodySink(t *testing.T) *bodySink {
	t.Helper()
	s := &bodySink{bodies: map[string]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.bodies[r.URL.Path] = string(b)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *bodySink) body(path string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[path]
}

// recordFor waits for the session's record of the request on path.
func recordFor(t *testing.T, client *control.Client, sessionID, path string) model.RequestRecord {
	t.Helper()
	var found model.RequestRecord
	waitForRequestRecord(t, client, sessionID, "request on "+path, func(rec model.RequestRecord) bool {
		if strings.HasPrefix(rec.Path, path) {
			found = rec
			return true
		}
		return false
	})
	return found
}

// A body that is still being produced reaches the upstream as it arrives,
// capture on or not: the upstream has the first part before the client sends
// the second. It is not captured; the response still is.
func TestStreamedRequestBodyIsForwardedAsItArrivesWithCaptureOn(t *testing.T) {
	gotFirst := make(chan struct{})
	var received atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first := make([]byte, len("part-1 "))
		if _, err := io.ReadFull(r.Body, first); err == nil {
			close(gotFirst)
		}
		rest, _ := io.ReadAll(r.Body)
		received.Store(string(first) + string(rest))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	client, sess, hc := streamingCaptureSessionClass(t, "cs.sock", upstream, model.RouteClassFirstParty)

	pr, pw := io.Pipe()
	var heldBack atomic.Bool
	go func() {
		_, _ = io.WriteString(pw, "part-1 ")
		select {
		case <-gotFirst:
		case <-time.After(3 * time.Second):
			heldBack.Store(true)
		}
		_, _ = io.WriteString(pw, "part-2")
		_ = pw.Close()
	}()
	req, err := http.NewRequest(http.MethodPost, "http://api.anthropic.com/upload", pr)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	if heldBack.Load() {
		t.Fatal("the upstream saw nothing of the body until the client had sent all of it")
	}
	if got, _ := received.Load().(string); got != "part-1 part-2" {
		t.Fatalf("upstream body = %q", got)
	}
	rec := recordFor(t, client, sess.ID, "/upload")
	if rec.BodyRef != nil {
		t.Errorf("a streamed body must not be captured, got a %d-byte capture", rec.BodyRef.Size)
	}
	if rec.ResponseBodyRef == nil {
		t.Errorf("the response is still captured")
	}
}

// A body that declares its length is captured up to requestBodyCapBytes; one
// byte more and it goes upstream uncaptured, intact.
func TestRequestBodyCaptureStopsAtTheCap(t *testing.T) {
	prev := requestBodyCapBytes
	requestBodyCapBytes = 32
	t.Cleanup(func() { requestBodyCapBytes = prev })
	upstream := newBodySink(t)
	client, sess, hc := streamingCaptureSessionClass(t, "cc.sock", upstream.Server, model.RouteClassFirstParty)
	within, over := strings.Repeat("a", 32), strings.Repeat("b", 33)
	for path, body := range map[string]string{"/within": within, "/over": over} {
		resp, err := hc.Post("http://api.anthropic.com"+path, "application/octet-stream", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := upstream.body(path); got != body {
			t.Fatalf("%s: upstream body = %q", path, got)
		}
	}
	status, err := client.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rec := recordFor(t, client, sess.ID, "/within")
	if rec.BodyRef == nil || rec.BodyRef.Size != 32 {
		t.Fatalf("a body at the cap is captured, got %+v", rec.BodyRef)
	}
	if got := pollBodyFile(t, filepath.Join(status.RuntimeDir, "bodies", rec.BodyRef.ID+".json")); string(got) != within {
		t.Fatalf("captured body = %q", got)
	}
	if rec := recordFor(t, client, sess.ID, "/over"); rec.BodyRef != nil {
		t.Fatalf("a body over the cap must not be captured, got %+v", rec.BodyRef)
	}
}

// A model request whose body cannot be captured is still rewritten and
// forwarded, and the record carries neither view of it: an upstream view
// without the client's would have nothing to be compared with.
func TestUncapturableModelRequestHasNeitherBodyView(t *testing.T) {
	upstream := newBodySink(t)
	paths, sess := routedSessionPaths(t, model.SessionRouteRequest{
		APIBaseURL:        upstream.URL,
		RouteClass:        model.RouteClassThirdPartyHidden,
		RouteSource:       model.RouteSourceExplicit,
		AuthMode:          model.AuthModePassthrough,
		AuthSource:        model.AuthSourceNone,
		ExactUpstreamHost: mustParse(t, upstream.URL).Hostname(),
		ExactUpstreamBase: upstream.URL,
		FailPolicy:        model.FailClosed,
		ModelAlias: model.ModelAliasConfig{
			Mode: model.ModelAliasRewrite, Strict: true, Source: "test",
			Forward: map[string]string{"claude-sonnet-4-6": "gateway/sonnet"},
		},
		CaptureRequestBodies: true,
	})
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(mustParse(t, "http://"+sess.ProxyListenAddr))}}
	send := func(body io.Reader) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "http://api.anthropic.com/v1/messages", body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	const messages = `{"model":"claude-sonnet-4-6","messages":[]}`
	client := control.NewClient(paths.SocketPath)

	// Streamed: no declared length.
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, messages)
		_ = pw.Close()
	}()
	send(pr)
	if got := upstream.body("/v1/messages"); !strings.Contains(got, `"gateway/sonnet"`) {
		t.Fatalf("the streamed request must still be rewritten, upstream got %s", got)
	}
	rec := recordFor(t, client, sess.ID, "/v1/messages")
	if rec.BodyRef != nil || rec.UpstreamBodyRef != nil {
		t.Fatalf("a streamed model request carries no body view, got client=%+v upstream=%+v", rec.BodyRef, rec.UpstreamBodyRef)
	}
	if rec.Model != "claude-sonnet-4-6" || rec.UpstreamModel != "gateway/sonnet" {
		t.Errorf("the model view is recorded all the same: %q -> %q", rec.Model, rec.UpstreamModel)
	}

	// The same request with its length declared has both.
	send(strings.NewReader(messages))
	var both model.RequestRecord
	waitForRequestRecord(t, client, sess.ID, "the captured model request", func(r model.RequestRecord) bool {
		if strings.HasPrefix(r.Path, "/v1/messages") && r.BodyRef != nil {
			both = r
			return true
		}
		return false
	})
	if both.UpstreamBodyRef == nil {
		t.Fatalf("a captured, rewritten request carries the upstream view too")
	}
	bodies := filepath.Join(paths.RuntimeDir, "bodies")
	if got := pollBodyFile(t, filepath.Join(bodies, both.BodyRef.ID+".json")); string(got) != messages {
		t.Errorf("client view = %s", got)
	}
	if got := pollBodyFile(t, filepath.Join(bodies, both.UpstreamBodyRef.ID+".json")); !strings.Contains(string(got), `"gateway/sonnet"`) {
		t.Errorf("upstream view = %s", got)
	}
}
