package supervisor

import (
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/Hoper-J/ccwrap/internal/model"
)

// A session's route is the traffic addressed to Anthropic's hosts. ccwrap
// decrypts it, routes it, captures it when asked, and reports on it: the
// failure count, the issues and Health are about Claude Code's requests
// there.
//
// Whatever else passes through the session proxy, from Claude Code or from a
// command it runs, is only carried: a CONNECT tunnel (handleBlindTunnel), a
// plain-HTTP request to some other host (forwardCarried), telemetry (which
// --capture-telemetry opens for reading, and nothing more). It goes as it
// came. Of a tunnel or a plain-HTTP request the session keeps where it went
// and how it ended, nothing of what it said. What such a host answers is not
// the session's business, and neither is one that cannot be reached: a model
// request that works disproves neither, so neither can be an issue it
// resolves (issueForError).

// carriedFailureHint is the suggestion for traffic ccwrap could not deliver
// outside the session's route.
const carriedFailureHint = "check target reachability and egress proxy configuration"

// blindTunnelErrorClassPrefix marks the errors of a CONNECT tunnel, which is
// always to a host that is not Anthropic's.
const blindTunnelErrorClassPrefix = "blind_tunnel_"

// forwardCarried sends a plain-HTTP request for a host that is not Anthropic's
// on to that host: the cleartext counterpart of a blind tunnel. target is the
// URL the request named.
//
// The record keeps the method, the host, the path without its query and the
// status, plus ccwrap's own reason when it could not reach the host. Headers
// and bodies stay out of it: ccwrap knows which headers carry a credential on
// the Anthropic API, and cannot know that of another service.
func (sp *sessionProxy) forwardCarried(w http.ResponseWriter, r *http.Request, ap *posture, start time.Time, target *url.URL, host string) {
	sessionID := sp.session.public.ID
	var failure *model.RequestFailure
	proxy := &httputil.ReverseProxy{
		Transport:     sp.upstreamTransport(ap.r.egress),
		FlushInterval: -1,
		ErrorLog:      sp.supervisor.logger,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = cloneURL(target)
			pr.Out.Host = target.Host
			pr.Out.RequestURI = ""
			pr.Out.Header.Del("Proxy-Connection")
			pr.Out.Header.Del("Proxy-Authorization")
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			// The request row says what happened; the session's errors and
			// issues are about its route.
			failure = ccwrapFailure(err.Error(), carriedFailureHint, "")
			sp.supervisor.recordTrace(sessionID, model.TraceRecord{
				Timestamp: time.Now(),
				SessionID: sessionID,
				Category:  "forward_proxy",
				Summary:   "plain HTTP request failed",
				Detail:    fmt.Sprintf("%s: %v", host, err),
			})
			http.Error(w, err.Error(), http.StatusBadGateway)
		},
	}
	rw := newCaptureResponseWriter(w)
	aborted := serveAbortable(proxy, rw, r)
	sp.supervisor.recordRequest(sessionID, model.RequestRecord{
		Timestamp:          start,
		SessionID:          sessionID,
		Method:             r.Method,
		LogicalTargetHost:  host,
		ActualUpstreamHost: target.Hostname(),
		Path:               pathForRecord(r.URL, false),
		StatusCode:         rw.StatusCode(),
		LatencyMS:          time.Since(start).Milliseconds(),
		StreamState:        detectStreamState(r, rw.HeaderSnapshot()),
		// The posture the request ran under, as a tunnel records it.
		ActiveProfileName:     ap.r.profileName,
		ActiveProfileProvider: ap.r.profileProvider,
		Failure:               failure,
	})
	if aborted {
		panic(http.ErrAbortHandler)
	}
}
