package model

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRequestBodyRefOmitemptyAndRoundTrip(t *testing.T) {
	b, _ := json.Marshal(RequestRecord{Method: "POST"})
	if strings.Contains(string(b), "body_ref") {
		t.Fatalf("nil BodyRef must be omitted: %s", b)
	}
	rec := RequestRecord{
		Method:  "POST",
		BodyRef: &RequestBodyRef{ID: "r1", Size: 42, SHA256: "abc", CapturedAt: time.Unix(1, 0).UTC()},
	}
	out, _ := json.Marshal(rec)
	if !strings.Contains(string(out), `"body_ref"`) || !strings.Contains(string(out), `"sha256":"abc"`) {
		t.Fatalf("BodyRef must serialize: %s", out)
	}
	var back RequestRecord
	if err := json.Unmarshal(out, &back); err != nil || back.BodyRef == nil || back.BodyRef.Size != 42 {
		t.Fatalf("round-trip failed: %v %+v", err, back.BodyRef)
	}
	if ControlAPIVersion != "v1" {
		t.Fatalf("ControlAPIVersion must stay v1 (additive change), got %q", ControlAPIVersion)
	}
}

// TestSessionCaptureBodiesJSON locks the wire shape for the per-session
// captureBodies flag that the inspect ribbon's Bodies cell reads + the
// runtime /capture/bodies toggle reports. Defaults to off ⇒ omitempty so
// pre-toggle wire shape is unchanged; flipped to on ⇒ "capture_bodies":true.
func TestSessionCaptureBodiesJSON(t *testing.T) {
	t.Run("omitempty-when-false", func(t *testing.T) {
		s := Session{ID: "s1", State: "running"}
		b, _ := json.Marshal(s)
		if strings.Contains(string(b), "capture_bodies") {
			t.Fatalf("CaptureBodies=false must be omitted: %s", b)
		}
	})
	t.Run("emitted-when-true", func(t *testing.T) {
		s := Session{ID: "s1", State: "running", CaptureBodies: true}
		b, _ := json.Marshal(s)
		if !strings.Contains(string(b), `"capture_bodies":true`) {
			t.Fatalf("CaptureBodies=true must serialize as capture_bodies:true: %s", b)
		}
	})
}

// TestSessionCaptureBodiesUnmaskedJSON locks the omitempty wire shape for
// the CCWRAP_UNMASK_CREDENTIALS=1 surface field. Most users never enable the
// env so the field MUST be omitted by default (keeps the existing wire
// surface unchanged); emitted only when explicitly true so the inspect
// ribbon can render the danger marker.
func TestSessionCaptureBodiesUnmaskedJSON(t *testing.T) {
	t.Run("omitempty-when-false", func(t *testing.T) {
		s := Session{ID: "s1", State: "running"}
		b, _ := json.Marshal(s)
		if strings.Contains(string(b), "capture_bodies_unmasked") {
			t.Fatalf("CaptureBodiesUnmasked=false must be omitted: %s", b)
		}
	})
	t.Run("emitted-when-true", func(t *testing.T) {
		s := Session{ID: "s1", State: "running", CaptureBodiesUnmasked: true}
		b, _ := json.Marshal(s)
		if !strings.Contains(string(b), `"capture_bodies_unmasked":true`) {
			t.Fatalf("CaptureBodiesUnmasked=true must serialize: %s", b)
		}
	})
}

func TestRelaunchClassConstants(t *testing.T) {
	if RelaunchLive != "live" {
		t.Fatalf("RelaunchLive = %q, want \"live\"", RelaunchLive)
	}
	if RelaunchNeedsRelaunch != "needs_relaunch" {
		t.Fatalf("RelaunchNeedsRelaunch = %q, want \"needs_relaunch\"", RelaunchNeedsRelaunch)
	}
	var rc RelaunchClass = RelaunchLive
	_ = rc
}

// Another program's request is not one of the session's model requests: a
// record so marked counts toward neither the failure count nor the issues,
// and the marker stays off the wire for every other record.
func TestOtherProgramRecordIsNotAModelRequest(t *testing.T) {
	own := RequestRecord{Method: "POST", LogicalTargetHost: "api.anthropic.com", Path: "/v1/messages?beta=true", StatusCode: 401}
	if !own.ModelRequest() || !own.FailedModelRequest() {
		t.Fatalf("Claude Code's failed /v1/messages must count: %+v", own)
	}
	other := own
	other.OtherProgram = true
	if other.ModelRequest() || other.FailedModelRequest() {
		t.Fatalf("another program's /v1/messages must not count: %+v", other)
	}
	b, _ := json.Marshal(own)
	if strings.Contains(string(b), "other_program") {
		t.Fatalf("OtherProgram=false must be omitted: %s", b)
	}
	b, _ = json.Marshal(other)
	if !strings.Contains(string(b), `"other_program":true`) {
		t.Fatalf("OtherProgram=true must serialize as other_program:true: %s", b)
	}
}

// A model request is Claude Code's model turn: POST /v1/messages to the
// Anthropic API host. The same path on any other host is traffic the session
// only carries, and a record that names no host is not known to be one.
func TestModelRequestIsOnTheAnthropicAPIHost(t *testing.T) {
	for _, c := range []struct {
		method, host, path string
		want               bool
	}{
		{"POST", "api.anthropic.com", "/v1/messages", true},
		{"POST", "api.anthropic.com", "/v1/messages?beta=true", true},
		{"POST", "api.anthropic.com", "/v1/messages/", true},
		{"post", "API.Anthropic.com.", "/v1/messages", true},
		{"POST", "api-staging.anthropic.com", "/v1/messages", true},
		{"POST", "api.anthropic.com", "/v1/messages/count_tokens", false},
		{"GET", "api.anthropic.com", "/v1/messages", false},
		// A gateway of the user's own, a local model server, a lookalike.
		{"POST", "gateway.internal", "/v1/messages", false},
		{"POST", "192.168.1.20", "/v1/messages", false},
		{"POST", "api.anthropic.com.example.org", "/v1/messages", false},
		{"POST", "notapi.anthropic.com", "/v1/messages", false},
		// Anthropic's other hosts are not where model turns go.
		{"POST", "platform.claude.com", "/v1/messages", false},
		{"POST", "", "/v1/messages", false},
	} {
		rec := RequestRecord{Method: c.method, LogicalTargetHost: c.host, Path: c.path, StatusCode: 500}
		if got := rec.ModelRequest(); got != c.want {
			t.Errorf("%s %s%s: ModelRequest = %v, want %v", c.method, c.host, c.path, got, c.want)
		}
		if got := rec.FailedModelRequest(); got != c.want {
			t.Errorf("%s %s%s: FailedModelRequest = %v, want %v", c.method, c.host, c.path, got, c.want)
		}
	}
}
