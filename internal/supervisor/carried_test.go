package supervisor

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hoper-J/ccwrap/internal/control"
	"github.com/Hoper-J/ccwrap/internal/model"
	"github.com/Hoper-J/ccwrap/internal/ui"
)

// Traffic to a host that is not Anthropic's is off the session's route: the
// session carries it and judges nothing about it (carried.go). These tests
// send it the way a command Claude Code runs does, through the session proxy.

// deadAddr is a loopback address nothing listens on.
func deadAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// A request to another host that happens to speak the Messages API (a gateway
// of the user's own, a local model server) reaches that host as it came, and
// is not one of the session's model requests: its failure opens nothing, and
// its success does not close what Claude Code's failures opened.
func TestCarriedRequestStaysOutOfSessionHealth(t *testing.T) {
	fx := newOtherProgramFixture(t, testPlaceholder)
	other := newRecordingOrigin(t, "other")
	const conversation = "11111111-2222-3333-4444-555555555555"

	// Sent the way a second Claude Code pointed at that host would send it:
	// its marks do not make the request the session's.
	other.answer(http.StatusUnauthorized)
	status, body := fx.send(t, http.MethodPost, other.URL+"/v1/messages?beta=true", messagesBody,
		"X-Api-Key", "sk-lan", "User-Agent", claudeCodeUA, ui.ClaudeSessionHeader, conversation, "Proxy-Authorization", "Basic cHJveHk6cHc=")
	if status != http.StatusUnauthorized || !strings.Contains(body, "refused by other") {
		t.Fatalf("the program must get that host's own answer: %d %s", status, body)
	}
	got := other.only(t, "the carried request")
	if got.URI != "/v1/messages?beta=true" || got.Body != messagesBody {
		t.Errorf("the host must get the request as it came: %s %s", got.URI, got.Body)
	}
	if got.Header.Get("X-Api-Key") != "sk-lan" || got.Header.Get("X-Gateway-Tenant") != "" || got.Header.Get("Proxy-Authorization") != "" {
		t.Errorf("the host must get the program's own headers, without the route's or the proxy's: %v", got.Header)
	}
	if n := len(fx.gateway.requests()) + len(fx.public.requests()); n != 0 {
		t.Fatalf("neither the gateway nor Anthropic may see it, saw %d", n)
	}

	rec := fx.record(t, "/v1/messages")
	if rec.ModelRequest() || rec.OtherProgram || recordClass(rec) != "tunnel" {
		t.Errorf("a carried request is no model request and classes with the tunnels: model=%v other=%v class=%s", rec.ModelRequest(), rec.OtherProgram, recordClass(rec))
	}
	if rec.StatusCode != http.StatusUnauthorized || rec.Failure != nil {
		t.Errorf("the record keeps the status and nothing of the answer: %d %+v", rec.StatusCode, rec.Failure)
	}
	s := fx.session(t)
	if s.Health != model.HealthOK || len(s.Issues) != 0 || s.RecentFailedCount != 0 || s.RecentErrorCount != 0 {
		t.Fatalf("a carried request's failure must not touch the session: health=%s issues=%+v failed=%d errors=%d", s.Health, s.Issues, s.RecentFailedCount, s.RecentErrorCount)
	}
	if s.ClaudeSessionID != "" || s.ClaudeVersion != "" {
		t.Errorf("the session's conversation and version come from its own requests: %q %q", s.ClaudeSessionID, s.ClaudeVersion)
	}

	// Claude Code's request is refused by the gateway: that is the session's.
	fx.gateway.answer(http.StatusUnauthorized)
	fx.send(t, http.MethodPost, "https://api.anthropic.com/v1/messages", messagesBody, "Authorization", "Bearer "+testPlaceholder, "User-Agent", claudeCodeUA)
	waitForRequestRecord(t, fx.client, fx.sess.ID, "Claude Code's refused request", func(rec model.RequestRecord) bool {
		return rec.ModelRequest() && rec.StatusCode == http.StatusUnauthorized
	})
	s = fx.session(t)
	if s.RecentFailedCount != 1 || len(s.Issues) != 1 || s.Issues[0].ID != model.IssueCredentialsRejected || s.Issues[0].State != model.IssueOpen {
		t.Fatalf("Claude Code's failure must open the issue: failed=%d issues=%+v", s.RecentFailedCount, s.Issues)
	}

	// The other host now answers 200; the session's issue stays open.
	other.answer(http.StatusOK)
	if status, _ := fx.send(t, http.MethodPost, other.URL+"/v1/messages", messagesBody, "X-Api-Key", "sk-lan"); status != http.StatusOK {
		t.Fatalf("the carried request must succeed, got %d", status)
	}
	waitForRequestRecord(t, fx.client, fx.sess.ID, "the carried request that succeeded", func(rec model.RequestRecord) bool {
		return rec.LogicalTargetHost == "127.0.0.1" && rec.StatusCode == http.StatusOK
	})
	s = fx.session(t)
	if len(s.Issues) != 1 || s.Issues[0].State != model.IssueOpen || s.RecentFailedCount != 1 {
		t.Fatalf("a carried request's success must not resolve the session's issue: failed=%d issues=%+v", s.RecentFailedCount, s.Issues)
	}
}

// The record of a carried request holds where it went and how it ended, and
// nothing of what it said: no headers, whose credentials ccwrap could not
// tell apart on another service, no query, and no body even with capture on.
func TestCarriedRequestRecordsNoContent(t *testing.T) {
	gateway := newBodySink(t)
	other := newRecordingOrigin(t, "other")
	paths, sess := routedSessionPaths(t, model.SessionRouteRequest{
		APIBaseURL:           gateway.URL,
		RouteClass:           model.RouteClassThirdPartyHidden,
		RouteSource:          model.RouteSourceExplicit,
		AuthMode:             model.AuthModePassthrough,
		AuthSource:           model.AuthSourceNone,
		ExactUpstreamHost:    mustParse(t, gateway.URL).Hostname(),
		ExactUpstreamBase:    gateway.URL,
		FailPolicy:           model.FailClosed,
		CaptureRequestBodies: true,
	})
	client := control.NewClient(paths.SocketPath)
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(mustParse(t, "http://"+sess.ProxyListenAddr))}}
	post := func(rawURL, body string, headers ...string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, rawURL, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", rawURL, resp.StatusCode)
		}
	}

	// A header that carries a credential on some other service, a query that
	// carries one, and a body.
	post(other.URL+"/api/v4/upload?private_token=in-the-query", `{"secret":"in-the-body"}`, "Private-Token", "in-a-header", "Authorization", "Bearer in-authorization")
	if got := other.only(t, "the carried request"); got.Header.Get("Private-Token") != "in-a-header" || got.Body != `{"secret":"in-the-body"}` || got.URI != "/api/v4/upload?private_token=in-the-query" {
		t.Fatalf("the host must get the request as it came: %+v", got)
	}
	rec := recordFor(t, client, sess.ID, "/api/v4/upload")
	if len(rec.RequestHeaders) != 0 || rec.UpstreamHeaders != nil {
		t.Errorf("a carried request's headers are not recorded: %v %+v", rec.RequestHeaders, rec.UpstreamHeaders)
	}
	if rec.BodyRef != nil || rec.UpstreamBodyRef != nil || rec.ResponseBodyRef != nil {
		t.Errorf("a carried request's bodies are not captured: %+v %+v %+v", rec.BodyRef, rec.UpstreamBodyRef, rec.ResponseBodyRef)
	}
	if rec.Method != http.MethodPost || rec.LogicalTargetHost != "127.0.0.1" || rec.Path != "/api/v4/upload?<redacted>" || rec.StatusCode != http.StatusOK {
		t.Errorf("the record says where it went and how it ended: %+v", rec)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"in-a-header", "in-authorization", "in-the-query", "in-the-body"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the record holds %q: %s", secret, raw)
		}
	}

	// Capture is on: the session's own request, on the route, is captured.
	post("http://api.anthropic.com/v1/messages", messagesBody, "Content-Type", "application/json", "User-Agent", claudeCodeUA)
	own := recordFor(t, client, sess.ID, "/v1/messages")
	if own.BodyRef == nil || own.ResponseBodyRef == nil || own.RequestHeaders.Get("User-Agent") != claudeCodeUA {
		t.Fatalf("a request on the route keeps its headers and bodies: %+v", own)
	}
}

// A carried request ccwrap cannot deliver answers 502 with ccwrap's reason on
// its row. The host being down is not the session's upstream being down: no
// issue, no entry in the session's errors.
func TestCarriedRequestToAnUnreachableHost(t *testing.T) {
	fx := newOtherProgramFixture(t, testPlaceholder)
	status, _ := fx.send(t, http.MethodGet, "http://"+deadAddr(t)+"/health", "")
	if status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", status)
	}
	rec := fx.record(t, "/health")
	if rec.StatusCode != http.StatusBadGateway || rec.Failure == nil || rec.Failure.Source != "ccwrap" || rec.Failure.Message == "" || rec.Failure.Hint != carriedFailureHint {
		t.Fatalf("the row must say why ccwrap answered 502: %d %+v", rec.StatusCode, rec.Failure)
	}
	s := fx.session(t)
	if s.Health != model.HealthOK || len(s.Issues) != 0 || s.RecentFailedCount != 0 || s.RecentErrorCount != 0 {
		t.Fatalf("an unreachable host elsewhere must not touch the session: health=%s issues=%+v failed=%d errors=%d", s.Health, s.Issues, s.RecentFailedCount, s.RecentErrorCount)
	}
}

// A tunnel ccwrap cannot open has no row to say so, so it is listed in the
// session's errors; like any carried traffic it opens no issue.
func TestUnreachableTunnelOpensNoIssue(t *testing.T) {
	fx := newOtherProgramFixture(t, testPlaceholder)
	dead := deadAddr(t)
	raw, err := net.DialTimeout("tcp", fx.sess.ProxyListenAddr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	fmt.Fprintf(raw, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", dead, dead)
	resp, err := http.ReadResponse(bufio.NewReader(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("CONNECT status = %d, want 502", resp.StatusCode)
	}
	var listed []model.ErrorRecord
	deadline := time.Now().Add(5 * time.Second)
	for len(listed) == 0 && time.Now().Before(deadline) {
		listed, _ = fx.client.Errors(context.Background(), fx.sess.ID)
		if len(listed) == 0 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if len(listed) != 1 || listed[0].ErrorClass != "blind_tunnel_dial_failed" || listed[0].UpstreamHost != "127.0.0.1" || listed[0].SuggestedAction != carriedFailureHint {
		t.Fatalf("the failed tunnel must be listed: %+v", listed)
	}
	if s := fx.session(t); s.Health != model.HealthOK || len(s.Issues) != 0 || s.RecentFailedCount != 0 {
		t.Fatalf("a failed tunnel must open no issue: health=%s issues=%+v failed=%d", s.Health, s.Issues, s.RecentFailedCount)
	}
}

// A carried request is passed on as it arrives, both ways: the host has the
// first part of a body before the client sends the second, and the client has
// the first part of the answer before the host sends the rest. The answer
// declares its length and is no event stream, so nothing but the proxy's own
// flushing gets its first part out.
func TestCarriedRequestStreamsBothWays(t *testing.T) {
	gotFirst := make(chan struct{})
	release := make(chan struct{})
	var received atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first := make([]byte, len("part-1 "))
		if _, err := io.ReadFull(r.Body, first); err == nil {
			close(gotFirst)
		}
		rest, _ := io.ReadAll(r.Body)
		received.Store(string(first) + string(rest))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", "5")
		_, _ = io.WriteString(w, "Hel")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "lo")
	}))
	defer other.Close()
	fx := newOtherProgramFixture(t, testPlaceholder)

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
	req, err := http.NewRequest(http.MethodPost, other.URL+"/stream", pr)
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	resp, err := fx.hc.Do(req)
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	defer resp.Body.Close()
	first := make(chan string, 1)
	go func() {
		b := make([]byte, 3)
		if _, err := io.ReadFull(resp.Body, b); err != nil {
			first <- "read failed: " + err.Error()
			return
		}
		first <- string(b)
	}()
	select {
	case got := <-first:
		if got != "Hel" {
			close(release)
			t.Fatalf("first part of the answer = %q", got)
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("the client saw nothing of the answer until the host had sent all of it")
	}
	close(release)
	rest, _ := io.ReadAll(resp.Body)
	if string(rest) != "lo" {
		t.Fatalf("rest of the answer = %q", rest)
	}
	if heldBack.Load() {
		t.Fatal("the host saw nothing of the body until the client had sent all of it")
	}
	if got, _ := received.Load().(string); got != "part-1 part-2" {
		t.Fatalf("the host's body = %q", got)
	}
	if rec := fx.record(t, "/stream"); rec.StreamState != model.StreamStateHTTP || rec.StatusCode != http.StatusOK {
		t.Errorf("record: %+v", rec)
	}
}
