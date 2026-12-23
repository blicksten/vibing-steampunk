// handlers_debug_session.go gives the MCP server a debug session that outlives a
// single tool call.
//
// This is the piece the debugger was missing. Attaching to a debuggee hands back
// a reference that lives in an ABAP roll area, and every later operation hangs
// off it — so a client that opens a connection per call attaches in one and
// finds nothing in the next. That is why the debugger tools shipped disabled and
// why a WebSocket to ZADT_VSP was built to hold the session for them.
//
// An MCP server is a long-lived process, so it can simply hold the session
// itself: one pinned RFC conversation, or one stateful ADT session where there
// is no RFC channel, kept from the first debug call to the detach. No daemon and
// no Z code.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oisee/vibing-steampunk/pkg/adt"
	"github.com/oisee/vibing-steampunk/pkg/saprfc"

	openrfc "github.com/oisee/open-rfc-go/rfc"
)

// debugCallTimeout has to outlast a blocking listener, which is a request that
// deliberately does not answer until a debuggee stops.
const debugCallTimeout = 5 * time.Minute

// debugSession is the server's one debugger and whatever carries it.
type debugSession struct {
	dbg *saprfc.Debugger
	// conn is the RFC client whose connection the session pinned, kept so it can
	// be closed with the session. Nil on the HTTPS route.
	conn *openrfc.Client
	// route names the transport in every answer, because the two differ in what
	// they can do — bp_list reads the server's own breakpoint table only over
	// RFC — and a caller that cannot see which one it got cannot know that.
	route string
	user  string
	// http is the session's own ADT transport on the HTTPS route, closed with
	// the session: behind a transport command it owns a helper process. Nil
	// on the RFC route.
	http *adt.Transport

	// refs counts the calls using the session, retired is set when it leaves
	// the cache, and detach says whether its teardown releases a debuggee. All
	// three are guarded by Server.debugMu. A retired session is torn down when
	// the last call using it lets go, never under a call still running on it.
	refs    int
	retired bool
	detach  bool
}

// errDebugSessionGone is returned when the session a call wanted was detached
// or replaced before the call could use it.
var errDebugSessionGone = errors.New("debug session is no longer active; call again")

// acquireDebugger is debugger plus a reference the caller must give back with
// releaseDebugSession, so the session is not torn down while the call uses it.
func (s *Server) acquireDebugger(ctx context.Context) (*debugSession, error) {
	sess, err := s.debugger(ctx)
	if err != nil {
		return nil, err
	}
	s.debugMu.Lock()
	defer s.debugMu.Unlock()
	if s.debugSess != sess {
		return nil, errDebugSessionGone
	}
	sess.refs++
	return sess, nil
}

// releaseDebugSession gives back a reference from acquireDebugger or
// reopenDebugOverHTTPS, and tears the session down if it was the last one on a
// retired session.
func (s *Server) releaseDebugSession(ctx context.Context, sess *debugSession) {
	s.debugMu.Lock()
	sess.refs--
	done := sess.retired && sess.refs == 0
	s.debugMu.Unlock()
	if done {
		sess.teardown(ctx)
	}
}

// retireLocked takes sess out of the cache. It reports whether nothing uses
// sess any more, in which case the caller tears it down after unlocking.
// The caller holds debugMu and has checked that sess is the cached session.
func (s *Server) retireLocked(sess *debugSession, detach bool) bool {
	s.debugSess = nil
	sess.retired = true
	sess.detach = detach
	return sess.refs == 0
}

// teardown releases the debuggee when the session was detached, then gives the
// connection back. Last, after the detach has gone over it: a transport
// command's helper is told to exit.
func (sess *debugSession) teardown(ctx context.Context) {
	if sess.detach {
		_ = sess.dbg.ADTDetach(ctx)
	}
	_ = sess.dbg.Close(ctx)
	if sess.conn != nil {
		_ = sess.conn.Close(ctx)
	}
	if sess.http != nil {
		_ = sess.http.CloseTransport()
	}
}

// debugger returns the server's debug session, opening one on first use.
//
// RFC is preferred when the system has a gateway: the tunnel carries the same
// ADT resources, and a pinned conversation additionally reaches the ZADT_DEBUG
// facade where it is installed. HTTPS is the fallback and is not a lesser one —
// the conformance test requires both to answer identically.
func (s *Server) debugger(ctx context.Context) (*debugSession, error) {
	s.debugMu.Lock()
	defer s.debugMu.Unlock()
	if s.debugSess != nil {
		return s.debugSess, nil
	}

	user := s.config.Username
	if c, err := s.dialRFC(ctx, nil); err == nil {
		dbg, derr := saprfc.NewDebugger(ctx, c, user)
		if derr == nil {
			s.debugSess = &debugSession{dbg: dbg, conn: c, route: "rfc", user: user}
			return s.debugSess, nil
		}
		_ = c.Close(ctx)
	}

	transport, httpTransport, err := s.statefulADTSession()
	if err != nil {
		return nil, fmt.Errorf("no debug session: neither an RFC channel nor a stateful ADT session could be opened: %w", err)
	}
	s.debugSess = &debugSession{
		dbg:   saprfc.NewADTDebugger(transport, user),
		route: "https",
		user:  user,
		http:  httpTransport,
	}
	return s.debugSess, nil
}

// runDebugOp runs op on sess. When op fails because the session's pinned RFC
// conversation is closed, the cached session is dropped and replaced, once, by
// a stateful HTTPS session: a conversation that is closed stays closed, and
// keeping it cached would fail every later call the same way.
//
// Only a call that changes nothing may run again on the new session (replay):
// reads. Any other call returns the error with a hint to call again, because
// it may already have changed something, and the new session may be one that
// another call opened.
//
// note is non-empty when the session was replaced and the replay succeeded.
// An error that is not a closed RFC conversation comes back unchanged.
func (s *Server) runDebugOp(ctx context.Context, sess *debugSession, tool string, replay bool, op func(*debugSession) error) (note string, err error) {
	err = op(sess)
	if err == nil || sess.route != "rfc" || !errors.Is(err, openrfc.ErrClosed) {
		return "", err
	}
	lost := fmt.Sprintf("debug session over RFC lost its connection (%v)", err)
	next, rerr := s.reopenDebugOverHTTPS(ctx, sess)
	if rerr != nil {
		return "", fmt.Errorf("%s; reopen failed: %w", lost, rerr)
	}
	defer s.releaseDebugSession(ctx, next)
	route := strings.ToUpper(next.route)
	if !replay {
		return "", fmt.Errorf("%s; reopened over %s, call %s again", lost, route, tool)
	}
	if err2 := op(next); err2 != nil {
		return "", fmt.Errorf("%s; reopened over %s, which failed too: %w", lost, route, err2)
	}
	return fmt.Sprintf("(%s; reopened over %s)", lost, route), nil
}

// reopenDebugOverHTTPS replaces the lost RFC session with a stateful HTTPS one
// and retires the lost one, which is closed when the last call using it lets
// go. Only the call that finds lost still cached replaces it. If another call
// has already replaced it, that replacement is used and nothing is torn down
// here; if the cache is empty (a detach, or a reopen that failed), nothing is
// reopened. The returned session carries a reference the caller gives back
// with releaseDebugSession.
func (s *Server) reopenDebugOverHTTPS(ctx context.Context, lost *debugSession) (*debugSession, error) {
	s.debugMu.Lock()
	if s.debugSess != lost {
		next := s.debugSess
		if next == nil {
			s.debugMu.Unlock()
			return nil, errors.New("debug session is no longer active")
		}
		next.refs++
		s.debugMu.Unlock()
		return next, nil
	}
	transport, httpTransport, err := s.statefulADTSession()
	closeLost := s.retireLocked(lost, false)
	var next *debugSession
	if err == nil {
		next = &debugSession{
			dbg:   saprfc.NewADTDebugger(transport, lost.user),
			route: "https",
			user:  lost.user,
			http:  httpTransport,
			refs:  1,
		}
		s.debugSess = next
	}
	s.debugMu.Unlock()

	// The conversation is gone, so the teardown requests fail fast; Close still
	// gives the pinned connection and the client back.
	if closeLost {
		lost.teardown(ctx)
	}
	if err != nil {
		return nil, err
	}
	return next, nil
}

// statefulADTTransport builds the HTTPS session the debugger holds for its whole
// life. It is deliberately not the server's ordinary ADT client: that one is
// stateless by design, and a stateless session is exactly what cannot hold a
// debuggee.
func (s *Server) statefulADTTransport() (saprfc.ADTTransport, error) {
	t, _, err := s.statefulADTSession()
	return t, err
}

// statefulADTSession is statefulADTTransport plus the adt.Transport under it,
// which the session closes when it ends.
func (s *Server) statefulADTSession() (saprfc.ADTTransport, *adt.Transport, error) {
	if s.config.BaseURL == "" {
		return nil, nil, fmt.Errorf("no system URL configured")
	}
	opts := []adt.Option{
		adt.WithClient(s.config.Client),
		adt.WithLanguage(s.config.Language),
		adt.WithSessionType(adt.SessionStateful),
		// The listener is a request that does not answer until something stops.
		adt.WithTimeout(debugCallTimeout),
	}
	if s.config.InsecureSkipVerify {
		opts = append(opts, adt.WithInsecureSkipVerify())
	}
	// The debug session is its own connection; it carries the server's pin.
	if s.adtClient != nil {
		if pin, _, _ := s.adtClient.IdentityStatus(); pin != nil {
			opts = append(opts, adt.WithExpect(*pin))
		}
	}
	// A transport command is a connection of its own too: the debug session
	// gets its own helper process, and so its own session behind it.
	if len(s.config.TransportCmd) > 0 {
		opts = append(opts, adt.WithTransportCmd(s.config.TransportCmd))
	}
	user, password := s.config.Username, s.config.Password
	if len(s.config.Cookies) > 0 {
		opts = append(opts, adt.WithCookies(s.config.Cookies))
		user, password = "", ""
	}
	cfg := adt.NewConfig(s.config.BaseURL, user, password, opts...)
	t := adt.NewTransport(cfg)
	t.ShareLogon(s.adtClient)
	return saprfc.HTTPSession(t), t, nil
}

// closeDebugSession releases the debuggee, removes the listener registration and
// gives the connection back. Leaving a debuggee attached suspends somebody's
// work process until their call times out, so this runs on detach and on server
// shutdown, not only when a caller remembers.
//
// A call still running on the session keeps it open; the last one to let go
// does the teardown.
func (s *Server) closeDebugSession(ctx context.Context) {
	s.debugMu.Lock()
	sess := s.debugSess
	done := sess != nil && s.retireLocked(sess, true)
	s.debugMu.Unlock()
	if done {
		sess.teardown(ctx)
	}
}
