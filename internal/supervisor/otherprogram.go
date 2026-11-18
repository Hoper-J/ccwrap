package supervisor

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Hoper-J/ccwrap/internal/model"
	"github.com/Hoper-J/ccwrap/internal/ui"
)

// A session's route, credential and model aliases are for the requests of
// its Claude Code. The commands Claude Code runs inherit the session proxy,
// so a program with an Anthropic credential of its own (a project's tests, a
// curl) reaches api.anthropic.com through it too. ccwrap replaces only the
// placeholder credential it issued, never one a program brought: such a
// request goes to the host it named, as it came.

// anthropicCredentialHeaders are the headers an Anthropic API credential
// travels in.
var anthropicCredentialHeaders = []string{"Authorization", "X-Api-Key"}

// otherProgramRequest reports whether r, addressed to logicalHost, is another
// program's: an Anthropic API host, a credential that is not the session's
// placeholder, and nothing that marks the request as Claude Code's.
//
// A session with no placeholder was launched on Claude Code's own login, so
// Claude Code's requests carry a real credential too, and many of its side
// requests carry it without Claude Code's User-Agent. There only the
// Messages API is judged: Claude Code always sends its User-Agent and
// session id on it.
func (sp *sessionProxy) otherProgramRequest(r *http.Request, logicalHost string) bool {
	if !isAnthropicAPIHost(logicalHost) || claudeCodeRequest(r.Header) {
		return false
	}
	placeholder := sp.session.authPlaceholder
	if placeholder == "" && !isMessagesAPIPath(r.URL.Path) {
		return false
	}
	return carriesOwnCredential(r.Header, placeholder)
}

// claudeCodeRequest reports whether the headers are Claude Code's: its
// session id, or its User-Agent (claude-cli/<version> on API calls,
// claude-code/<version> on some others).
func claudeCodeRequest(h http.Header) bool {
	if h.Get(ui.ClaudeSessionHeader) != "" {
		return true
	}
	ua := h.Get("User-Agent")
	return strings.HasPrefix(ua, "claude-cli/") || strings.HasPrefix(ua, "claude-code/")
}

// isMessagesAPIPath reports the Messages API: /v1/messages and the calls
// under it (count_tokens, batches).
func isMessagesAPIPath(path string) bool {
	p := cleanAPIPath(path)
	return p == "/v1/messages" || strings.HasPrefix(p, "/v1/messages/")
}

// credentialValue is the credential a header value carries: the token of a
// Bearer Authorization, otherwise the value itself.
func credentialValue(v string) string {
	v = strings.TrimSpace(v)
	const scheme = "Bearer"
	if len(v) >= len(scheme) && strings.EqualFold(v[:len(scheme)], scheme) {
		if rest := v[len(scheme):]; rest == "" || rest[0] == ' ' || rest[0] == '\t' {
			return strings.TrimSpace(rest)
		}
	}
	return v
}

// carriesOwnCredential reports whether h holds an Anthropic credential other
// than placeholder.
func carriesOwnCredential(h http.Header, placeholder string) bool {
	for _, name := range anthropicCredentialHeaders {
		for _, v := range h.Values(name) {
			if c := credentialValue(v); c != "" && c != placeholder {
				return true
			}
		}
	}
	return false
}

// stripPlaceholderCredential drops the credential headers that hold the
// placeholder. Claude Code versions that pass their environment on to the
// commands they run hand them the placeholder as ANTHROPIC_AUTH_TOKEN, and
// an Anthropic SDK then sends it next to the key the program was given.
func stripPlaceholderCredential(h http.Header, placeholder string) {
	if placeholder == "" {
		return
	}
	for _, name := range anthropicCredentialHeaders {
		values := h.Values(name)
		var kept []string
		for _, v := range values {
			if credentialValue(v) != placeholder {
				kept = append(kept, v)
			}
		}
		if len(kept) == len(values) {
			continue
		}
		h.Del(name)
		for _, v := range kept {
			h.Add(name, v)
		}
	}
}

// forwardOtherProgram sends another program's request to the Anthropic host
// it named, outside the session's route: no synthetic answer, no model alias,
// no upstream headers, no credential of ccwrap's.
func (sp *sessionProxy) forwardOtherProgram(w http.ResponseWriter, r *http.Request, ap *posture, start time.Time, logicalHost string, hello *helloStack, order *wireOrder) {
	if sp.sessionEnded() {
		sp.refuseUnroutable(w, logicalHost, "session_ended", fmt.Errorf("session already ended"))
		return
	}
	base := publicAnthropicURL(logicalHost)
	sp.supervisor.recordTrace(sp.session.public.ID, model.TraceRecord{
		Timestamp: time.Now(),
		SessionID: sp.session.public.ID,
		Category:  "route",
		Summary:   "forwarding another program's request",
		Detail:    fmt.Sprintf("%s %s -> %s", r.Method, cleanAPIPath(r.URL.Path), logicalHost),
	})
	sp.forwardToUpstream(w, r, ap, start, forwardTarget{
		logicalHost:  logicalHost,
		upstreamHost: logicalHost,
		otherProgram: true,
		url:          func(in *url.URL) *url.URL { return joinTargetURL(base, in) },
		hello:        hello,
		wireOrder:    order,
	})
}
