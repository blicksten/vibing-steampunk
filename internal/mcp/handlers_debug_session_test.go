package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/oisee/vibing-steampunk/pkg/saprfc"

	openrfc "github.com/oisee/open-rfc-go/rfc"
)

// closedTunnel stands in for an RFC tunnel whose pinned conversation is gone.
type closedTunnel struct{ calls int }

func (c *closedTunnel) Do(context.Context, saprfc.ADTRequest) (*saprfc.ADTResponse, error) {
	c.calls++
	return nil, fmt.Errorf("SADT_REST_RFC_ENDPOINT: %w", openrfc.ErrClosed)
}

// adtFake answers the breakpoint resource over HTTPS and counts what it got.
type adtFake struct {
	mu          sync.Mutex
	gets, posts int
	failAll     bool
}

func (f *adtFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("X-CSRF-Token", "test-token")
	if !strings.HasSuffix(r.URL.Path, "/debugger/breakpoints") {
		w.WriteHeader(http.StatusOK)
		return
	}
	switch r.Method {
	case http.MethodGet:
		f.gets++
	case http.MethodPost:
		f.posts++
	}
	if f.failAll {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	switch r.Method {
	case http.MethodGet:
		w.WriteHeader(http.StatusOK)
	case http.MethodPost:
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><dbg:breakpoints xmlns:dbg="http://www.sap.com/adt/debugger"/>`))
	default:
		w.WriteHeader(http.StatusOK)
	}
}

func (f *adtFake) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets, f.posts
}

// lostRFCServer returns a server whose cached debug session is on the RFC
// route with a closed conversation, and whose HTTPS route reaches fake.
func lostRFCServer(t *testing.T, fake *adtFake) (*Server, *closedTunnel) {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	s := NewServer(&Config{BaseURL: srv.URL, Client: "001", Username: "TESTUSER", Password: "x", Mode: "expert"})
	tunnel := &closedTunnel{}
	s.debugSess = &debugSession{dbg: saprfc.NewADTDebugger(tunnel, "TESTUSER"), route: "rfc", user: "TESTUSER"}
	t.Cleanup(func() { s.closeDebugSession(context.Background()) })
	return s, tunnel
}

func TestGetBreakpointsReopensOverHTTPSAfterClosedRFC(t *testing.T) {
	fake := &adtFake{}
	s, tunnel := lostRFCServer(t, fake)
	lost := s.debugSess

	res, err := s.handleGetBreakpoints(context.Background(), mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	text := toolResultText(t, res)
	if res.IsError {
		t.Fatalf("want an answer over HTTPS, got error %q", text)
	}
	if !strings.Contains(text, "debug session over RFC lost its connection (") || !strings.Contains(text, "; reopened over HTTPS)") {
		t.Errorf("answer does not say the route changed: %q", text)
	}
	if tunnel.calls != 1 {
		t.Errorf("closed tunnel called %d times, want 1", tunnel.calls)
	}
	if s.debugSess == nil || s.debugSess == lost || s.debugSess.route != "https" {
		t.Fatalf("cached session not replaced by an HTTPS one: %+v", s.debugSess)
	}
	if gets, _ := fake.counts(); gets != 1 {
		t.Errorf("HTTPS GETs = %d, want 1", gets)
	}
}

func TestDeleteAllIsNotReplayedAfterClosedRFC(t *testing.T) {
	fake := &adtFake{}
	s, tunnel := lostRFCServer(t, fake)
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"breakpoint_id": "all"}

	res, err := s.handleDeleteBreakpoint(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	text := toolResultText(t, res)
	if !res.IsError || !strings.Contains(text, "call DeleteBreakpoint again") {
		t.Fatalf("want an error with the hint to call again, got %q", text)
	}
	if tunnel.calls != 1 {
		t.Errorf("closed tunnel called %d times, want 1", tunnel.calls)
	}
	if _, posts := fake.counts(); posts != 0 {
		t.Errorf("HTTPS POSTs = %d, want 0", posts)
	}
}

func TestReopenAfterDetachInstallsNothing(t *testing.T) {
	s, _ := lostRFCServer(t, &adtFake{})
	lost := s.debugSess
	s.closeDebugSession(context.Background())

	if _, err := s.reopenDebugOverHTTPS(context.Background(), lost); err == nil {
		t.Fatal("want an error once the session was detached")
	}
	if s.debugSess != nil {
		t.Errorf("a pending reopen brought a session back after detach: %+v", s.debugSess)
	}
}

func TestDetachWaitsForRunningCall(t *testing.T) {
	s, _ := lostRFCServer(t, &adtFake{})
	sess, err := s.acquireDebugger(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s.closeDebugSession(context.Background())
	if s.debugSess != nil || !sess.retired || sess.refs != 1 {
		t.Fatalf("want a retired session still held by the call, got refs=%d retired=%v", sess.refs, sess.retired)
	}
	s.releaseDebugSession(context.Background(), sess)
	if sess.refs != 0 {
		t.Errorf("refs = %d after release, want 0", sess.refs)
	}
}

func TestSetBreakpointIsNotReplayedAfterClosedRFC(t *testing.T) {
	fake := &adtFake{}
	s, tunnel := lostRFCServer(t, fake)
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"kind": "statement", "statement": "SELECT"}

	res, err := s.handleSetBreakpoint(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	text := toolResultText(t, res)
	if !res.IsError || !strings.Contains(text, "call SetBreakpoint again") {
		t.Fatalf("want an error with the hint to call again, got %q", text)
	}
	if tunnel.calls != 1 {
		t.Errorf("closed tunnel called %d times, want 1", tunnel.calls)
	}
	if gets, posts := fake.counts(); gets+posts != 0 {
		t.Errorf("SetBreakpoint was replayed over HTTPS: %d GETs, %d POSTs", gets, posts)
	}
	if s.debugSess == nil || s.debugSess.route != "https" {
		t.Errorf("the next call should find an HTTPS session, got %+v", s.debugSess)
	}
}

func TestSecondFailureNamesBothAttempts(t *testing.T) {
	fake := &adtFake{failAll: true}
	s, tunnel := lostRFCServer(t, fake)

	res, err := s.handleGetBreakpoints(context.Background(), mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	text := toolResultText(t, res)
	if !res.IsError || !strings.Contains(text, "lost its connection") || !strings.Contains(text, "which failed too") {
		t.Fatalf("want an error naming both attempts, got %q", text)
	}
	if tunnel.calls != 1 {
		t.Errorf("closed tunnel called %d times, want 1", tunnel.calls)
	}
	if gets, _ := fake.counts(); gets != 1 {
		t.Errorf("reopened session asked %d times, want 1 (one reopen per call)", gets)
	}
	if s.debugSess == nil || s.debugSess.route != "https" {
		t.Errorf("the next call should find the HTTPS session, got %+v", s.debugSess)
	}
}
