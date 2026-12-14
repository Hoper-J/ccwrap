// Package discovery observes the sessions published under a runtime dir and
// classifies each one: whether it answers, whether its supervisor has ended,
// or why it can be neither used nor removed.
//
// The classification is made here, once, from the three things an observer
// can look at: the session's manifest, what answers at its control socket,
// and whether its supervisor's pid is still the recorded process. Callers
// read State; none of them looks at that evidence again.
//
// The control socket is asked first. A session that answers as itself runs,
// whatever this observer's process table says about its supervisor's pid: an
// observer need not share that table (a container, a guest system), and may
// read it differently than the session's own version does. The process table
// only speaks for a session that did not answer.
package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Hoper-J/ccwrap/internal/app"
	"github.com/Hoper-J/ccwrap/internal/control"
	"github.com/Hoper-J/ccwrap/internal/manifest"
	"github.com/Hoper-J/ccwrap/internal/model"
	"github.com/Hoper-J/ccwrap/internal/procidentity"
)

// State is what an observer can say about one discovered session.
type State string

const (
	// Active: the control socket answers as this session.
	Active State = "active"
	// Reclaimable: the control socket does not answer as this session, the
	// supervisor has ended (its pid is gone, or names another process now),
	// and the session's runtime is still on disk. It is the only state
	// Cleanup removes.
	Reclaimable State = "reclaimable"
	// ControlUnavailable: the supervisor is running, and its control socket
	// does not answer as this session.
	ControlUnavailable State = "control_unavailable"
	// IdentityUncertain: the control socket does not answer as this session,
	// and whether the supervisor's pid is still the supervisor cannot be
	// told. It is never evidence that the supervisor ended.
	IdentityUncertain State = "identity_uncertain"
	// RuntimeMetadataMissing: the manifest is damaged or incomplete, or the
	// control socket it names is gone, and nothing shows that the supervisor
	// ended.
	RuntimeMetadataMissing State = "runtime_metadata_missing"
)

// Label is the word a session in this state is shown with: active, leftover
// (its supervisor ended and its runtime is still on disk), or unreachable (it
// can be neither used nor removed).
func (s State) Label() string {
	switch s {
	case Active:
		return "active"
	case Reclaimable:
		return "leftover"
	}
	return "unreachable"
}

// Tally counts sessions by the word they are shown with.
type Tally struct{ Active, Unreachable, Leftover int }

// Count tallies sessions.
func Count(sessions []Session) Tally {
	var t Tally
	for _, s := range sessions {
		switch s.State {
		case Active:
			t.Active++
		case Reclaimable:
			t.Leftover++
		default:
			t.Unreachable++
		}
	}
	return t
}

func (t Tally) String() string {
	return fmt.Sprintf("%d active · %d unreachable · %d leftover", t.Active, t.Unreachable, t.Leftover)
}

// Session is one discovered session: its manifest, its State, and the Reason
// for a State other than Active.
type Session struct {
	Manifest model.SessionManifest `json:"manifest"`
	State    State                 `json:"state"`
	Reason   string                `json:"reason,omitempty"`
}

// MarshalJSON adds the two fields ccwrap status --json carried before State
// existed, for the scripts that read them: reachable (the session answers)
// and stale (Cleanup would remove it).
func (s Session) MarshalJSON() ([]byte, error) {
	type plain Session
	return json.Marshal(struct {
		plain
		Reachable bool `json:"reachable"`
		Stale     bool `json:"stale"`
	}{plain(s), s.State == Active, s.State == Reclaimable})
}

// scanConcurrency caps how many sessions Scan classifies at once. Each may
// wait probeTimeout for its control socket, so an unbounded fanout against a
// directory full of silent sockets would burn goroutines.
const scanConcurrency = 16

// probeTimeout is how long a control socket has to say which session it
// serves.
const probeTimeout = 700 * time.Millisecond

// Scan classifies every session published under paths, newest first.
func Scan(paths app.Paths) ([]Session, error) {
	ids, err := sessionDirs(paths)
	if err != nil {
		return nil, err
	}
	// Manifests first: local and cheap.
	var out []Session
	var unsettled []int
	for _, id := range ids {
		s, settled, ok := published(paths, id)
		if !ok {
			continue
		}
		if !settled {
			unsettled = append(unsettled, len(out))
		}
		out = append(out, s)
	}
	// Then what takes asking, a bounded number of sessions at a time. Each
	// goroutine writes only its own element.
	sem := make(chan struct{}, scanConcurrency)
	var wg sync.WaitGroup
	for _, i := range unsettled {
		wg.Add(1)
		sem <- struct{}{}
		go func(s *Session) {
			defer wg.Done()
			defer func() { <-sem }()
			*s = classify(s.Manifest)
		}(&out[i])
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool {
		return out[i].Manifest.CreatedAt.After(out[j].Manifest.CreatedAt)
	})
	return out, nil
}

// sessionDirs lists the session directories under paths.
func sessionDirs(paths app.Paths) ([]string, error) {
	// Manifests name the control sockets ccwrap then talks to; none are
	// trusted from a runtime dir another user could have written them into.
	if err := app.CheckPrivateDir(paths.RuntimeDir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(paths.SessionsDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var ids []string
	for _, entry := range entries {
		if entry.IsDir() {
			ids = append(ids, entry.Name())
		}
	}
	return ids, nil
}

// published reads the manifest in session directory dirID. ok is false for a
// directory with no manifest file: that is not a published session. A launch
// makes the directory before it publishes the manifest, and nothing here
// tells that moment from what an interrupted launch left.
//
// A manifest that does not identify this directory's session says nothing
// about who owns the directory, so nothing else in it is looked at: the
// session is settled as RuntimeMetadataMissing, under the directory's name.
// Any other manifest is left for classify.
func published(paths app.Paths, dirID string) (s Session, settled, ok bool) {
	m, err := manifest.Read(manifest.Path(paths.SessionDir(dirID)))
	if errors.Is(err, fs.ErrNotExist) {
		return Session{}, false, false
	}
	reason := ""
	switch {
	case err != nil:
		m, reason = model.SessionManifest{}, "manifest unreadable: "+err.Error()
	case strings.TrimSpace(m.SessionID) == "":
		reason = "manifest has no session id"
	case m.SessionID != dirID:
		reason = fmt.Sprintf("manifest session_id %q does not match directory %q", m.SessionID, dirID)
	}
	if reason != "" {
		m.SessionID = dirID
		return Session{Manifest: m, State: RuntimeMetadataMissing, Reason: reason}, true, true
	}
	return Session{Manifest: m}, false, true
}

// classify settles the state of a session whose manifest identifies it: from
// its control socket first, and from its supervisor's process identity when
// the socket does not answer as this session.
func classify(m model.SessionManifest) Session {
	s := Session{Manifest: m}
	silence, noSocket := askSocket(m)
	if silence == "" {
		s.State = Active
		return s
	}
	if m.SupervisorPID <= 0 {
		s.State, s.Reason = RuntimeMetadataMissing, "manifest has no supervisor pid"
		return s
	}
	switch procidentity.Check(m.SupervisorPID, m.RecordedSupervisorIdentity()) {
	case procidentity.Gone:
		s.State, s.Reason = Reclaimable, fmt.Sprintf("supervisor pid %d is not running", m.SupervisorPID)
	case procidentity.Different:
		s.State, s.Reason = Reclaimable, fmt.Sprintf("supervisor pid %d now belongs to another process", m.SupervisorPID)
	case procidentity.Uncertain:
		s.State, s.Reason = IdentityUncertain, fmt.Sprintf("cannot tell whether pid %d is still its supervisor; %s", m.SupervisorPID, silence)
	default:
		// The supervisor runs. With no socket to ask, what is missing is the
		// way to it; with a socket that keeps silent, it is not answering.
		s.State, s.Reason = ControlUnavailable, silence
		if noSocket {
			s.State = RuntimeMetadataMissing
		}
	}
	return s
}

// askSocket asks the control socket m names which session it serves. silence
// is empty when it answers as m's session, and otherwise says why it did not;
// noSocket reports that there was no socket to ask.
func askSocket(m model.SessionManifest) (silence string, noSocket bool) {
	if m.ControlSocket == "" {
		return "manifest names no control socket", true
	}
	if _, err := os.Stat(m.ControlSocket); errors.Is(err, fs.ErrNotExist) {
		return "control socket is missing", true
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	status, err := control.NewClient(m.ControlSocket).Status(ctx)
	switch {
	case err != nil:
		return noAnswer(err), false
	case status.SessionID != "" && status.SessionID != m.SessionID:
		return "control socket answered as session " + status.SessionID, false
	case status.SocketPath != "" && status.SocketPath != m.ControlSocket:
		return "control socket answered for another path", false
	}
	return "", false
}

// noAnswer words a failed question to a control socket for a person, without
// the placeholder URL a request to a unix socket carries.
func noAnswer(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "control socket did not answer within " + probeTimeout.String()
	}
	var request *url.Error
	if errors.As(err, &request) {
		err = request.Err
	}
	return "control socket did not answer: " + err.Error()
}

// Recheck observes an Active session again, for a caller about to act on it:
// the scan that found it is a moment old. It goes by the manifest in s, and
// by the control socket and the process table as they are now. A session
// that was not Active is returned as it is.
func Recheck(s Session) Session {
	if s.State != Active {
		return s
	}
	return classify(s.Manifest)
}

// Err is nil for an Active session. For any other it says why the session
// cannot be asked or told anything: it has ended, or it is not answering.
func (s Session) Err() error {
	if s.State == Active {
		return nil
	}
	what := "is not answering"
	if s.State == Reclaimable {
		what = "has ended"
	}
	if s.Reason == "" {
		return fmt.Errorf("session %s %s", s.Manifest.SessionID, what)
	}
	return fmt.Errorf("session %s %s: %s", s.Manifest.SessionID, what, s.Reason)
}

// askTimeout is how long a supervisor has to answer for its session.
const askTimeout = 2 * time.Second

// Ask gets an Active session's state from its supervisor, within askTimeout
// or ctx's deadline, whichever comes first. A supervisor that does not know
// the session by its ID is asked for the session it has. A session that is
// not Active is not asked: the error is s.Err().
func Ask(ctx context.Context, s Session) (*model.Session, error) {
	if err := s.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	client := control.NewClient(s.Manifest.ControlSocket)
	sess, err := client.GetSession(ctx, s.Manifest.SessionID)
	if err == nil {
		return sess, nil
	}
	if list, listErr := client.ListSessions(ctx); listErr == nil && len(list) > 0 {
		return &list[0], nil
	}
	return nil, err
}

// Find classifies the one session sessionID names (see Match). It asks no
// other session's supervisor anything.
func Find(paths app.Paths, sessionID string) (*Session, error) {
	dirs, err := sessionDirs(paths)
	if err != nil {
		return nil, err
	}
	// A published session is listed under its directory's name, so the
	// directories that hold a manifest are the IDs to choose among.
	var ids []string
	for _, id := range dirs {
		if _, err := os.Stat(manifest.Path(paths.SessionDir(id))); !errors.Is(err, fs.ErrNotExist) {
			ids = append(ids, id)
		}
	}
	i, err := matchID(ids, sessionID)
	if err != nil {
		return nil, err
	}
	s, settled, ok := published(paths, ids[i])
	if !ok {
		// Its manifest went away since the listing: the session ended.
		return nil, fmt.Errorf("session %s not found", sessionID)
	}
	if !settled {
		s = classify(s.Manifest)
	}
	return &s, nil
}

// Match returns the session id names: the one with that ID, else the only
// one whose ID starts with it, so the 8-character IDs ccwrap prints work.
func Match(sessions []Session, id string) (*Session, error) {
	ids := make([]string, len(sessions))
	for i := range sessions {
		ids[i] = sessions[i].Manifest.SessionID
	}
	i, err := matchID(ids, id)
	if err != nil {
		return nil, err
	}
	return &sessions[i], nil
}

// matchID returns the index in ids of the one id names.
func matchID(ids []string, id string) (int, error) {
	if id == "" {
		return 0, errors.New("no session ID given")
	}
	var hits []int
	for i, sid := range ids {
		if sid == id {
			return i, nil
		}
		if strings.HasPrefix(sid, id) {
			hits = append(hits, i)
		}
	}
	switch len(hits) {
	case 0:
		return 0, fmt.Errorf("session %s not found", id)
	case 1:
		return hits[0], nil
	}
	names := make([]string, len(hits))
	for n, i := range hits {
		names[n] = ids[i]
	}
	sort.Strings(names)
	return 0, fmt.Errorf("%q matches several sessions (%s); use a longer session ID", id, strings.Join(names, ", "))
}

// Cleanup removes the runtime of every reclaimable session and returns their
// IDs. A session whose supervisor is not known to have ended is left alone,
// whatever else is wrong with it.
func Cleanup(paths app.Paths) ([]string, error) {
	sessions, err := Scan(paths)
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, sess := range sessions {
		if sess.State != Reclaimable {
			continue
		}
		dir := paths.SessionDir(sess.Manifest.SessionID)
		if err := os.RemoveAll(dir); err != nil {
			return removed, err
		}
		removed = append(removed, sess.Manifest.SessionID)
	}
	return removed, nil
}
