package adt

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// logonFake is a SAP that accepts one password and counts what it is sent.
// hold, when set, keeps every refusal back until that many are waiting.
type logonFake struct {
	*httptest.Server
	good            atomic.Value // string
	requests        atomic.Int64
	failedLogons    atomic.Int64
	upgrades        atomic.Int64
	hold            int64
	allArrived      chan struct{}
	waiting, answer atomic.Int64
}

func newLogonFake(t *testing.T, good string, hold int) *logonFake {
	t.Helper()
	f := &logonFake{hold: int64(hold), allArrived: make(chan struct{})}
	f.good.Store(good)
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *logonFake) serve(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	_, _ = io.Copy(io.Discard, r.Body)
	upgrade := strings.Contains(r.URL.Path, "/zadt_vsp")
	if upgrade {
		f.upgrades.Add(1)
	}
	_, password, ok := r.BasicAuth()
	if !ok || password != f.good.Load().(string) {
		f.failedLogons.Add(1)
		if f.hold > 0 {
			if f.waiting.Add(1) == f.hold {
				close(f.allArrived)
			}
			select {
			case <-f.allArrived:
			case <-time.After(10 * time.Second):
			}
		}
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if upgrade {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if strings.Contains(r.URL.Path, "/core/discovery") {
		w.Header().Set("X-CSRF-Token", "tok")
		return
	}
	f.answer.Add(1)
	_, _ = w.Write([]byte(`<tableData/>`))
}

func (f *logonFake) client(password string) *Client {
	return NewClient(f.URL, "testuser", password, WithClient("001"))
}

func query(c *Client) error {
	_, err := c.RunQuery(context.Background(), "SELECT mandt FROM t000", 1)
	return err
}

// heldBack reports whether err is a request that was not sent after a 401.
func heldBack(err error) bool {
	var refused *LogonRefusedError
	return errors.As(err, &refused)
}

// The first 401 is one failed logon. Nothing after it reaches the server: not
// the same query, not another read, a write, a token fetch, a ping or a second
// transport of the process.
func TestRefusedPasswordIsSentOnce(t *testing.T) {
	f := newLogonFake(t, "good", 0)
	c := f.client("bad")
	other := NewTransport(NewConfig(f.URL, "testuser", "bad"))
	other.ShareLogon(c)

	err := query(c)
	requireOutcome(t, err, RequestOutcome{Auth: AuthRefused, Operation: OperationNotSent})
	if n := f.requests.Load(); n != 1 {
		t.Fatalf("%d requests for the first query, want 1", n)
	}
	if c.LogonRefused() == nil {
		t.Fatal("the refusal is not remembered")
	}

	ctx := context.Background()
	for name, call := range map[string]func() error{
		"query": func() error { return query(c) },
		"read": func() error {
			_, err := c.transport.Request(ctx, "/sap/bc/adt/x", nil)
			return err
		},
		"stateful write": func() error {
			_, err := c.transport.Request(ctx, "/sap/bc/adt/x", &RequestOptions{Method: http.MethodPost, Stateful: true})
			return err
		},
		"token fetch":     func() error { return c.transport.fetchCSRFToken(ctx) },
		"ping":            func() error { return c.transport.Ping(ctx) },
		"other transport": func() error { _, err := other.Request(ctx, "/sap/bc/adt/x", nil); return err },
		"websocket":       func() error { return c.NewDebugWebSocketClient().Connect(ctx) },
	} {
		err := call()
		var apiErr *APIError
		if !heldBack(err) || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: error = %v, want the remembered 401", name, err)
			continue
		}
		if !strings.Contains(err.Error(), "authentication failed (401)") || !strings.Contains(err.Error(), "not sent") ||
			!strings.Contains(err.Error(), "TESTUSER") || strings.Contains(err.Error(), "bad") {
			t.Errorf("%s: text = %q", name, err)
		}
		if name == "query" || name == "read" || name == "stateful write" {
			requireOutcome(t, err, RequestOutcome{Auth: AuthRefused, Operation: OperationNotSent})
		}
	}
	if n, bad := f.requests.Load(), f.failedLogons.Load(); n != 1 || bad != 1 {
		t.Errorf("server saw %d requests, %d failed logons; want 1 and 1", n, bad)
	}
}

// A password that worked and is then refused: the query itself was sent, once,
// and neither the token nor the query is asked for again.
func TestPasswordRefusedLaterIsSentOnce(t *testing.T) {
	f := newLogonFake(t, "good", 0)
	c := f.client("good")
	if err := query(c); err != nil {
		t.Fatal(err)
	}
	f.good.Store("changed")
	before := f.requests.Load()
	requireOutcome(t, query(c), RequestOutcome{Auth: AuthRefused, Operation: OperationUnknown})
	requireOutcome(t, query(c), RequestOutcome{Auth: AuthRefused, Operation: OperationNotSent})
	if n, bad := f.requests.Load()-before, f.failedLogons.Load(); n != 1 || bad != 1 {
		t.Errorf("%d requests, %d failed logons after the change; want 1 and 1", n, bad)
	}
}

// Three queries are on the wire when SAP starts to refuse the password: three
// failed logons, one each, and nothing after them.
func TestSimultaneous401sAreNotRepeated(t *testing.T) {
	const parallel = 3
	f := newLogonFake(t, "good", parallel)
	c := f.client("good")
	if err := query(c); err != nil {
		t.Fatal(err)
	}
	f.good.Store("changed")
	before := f.requests.Load()

	var wg sync.WaitGroup
	errs := make([]error, parallel)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = query(c) }()
	}
	wg.Wait()
	for _, err := range errs {
		requireOutcome(t, err, RequestOutcome{Auth: AuthRefused, Operation: OperationUnknown})
	}
	for range 5 {
		requireOutcome(t, query(c), RequestOutcome{Auth: AuthRefused, Operation: OperationNotSent})
	}
	if n, bad := f.requests.Load()-before, f.failedLogons.Load(); n != parallel || bad != parallel {
		t.Errorf("%d requests, %d failed logons; want %d and %d", n, bad, parallel, parallel)
	}
}

// Requests that wait for the stateful context while the first of them is
// refused are held back when their turn comes.
func TestWaitingRequestsAreHeldBackAfterA401(t *testing.T) {
	f := newLogonFake(t, "good", 0)
	c := f.client("bad")
	c.transport.setCSRFToken("tok")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.transport.Request(context.Background(), "/sap/bc/adt/x", &RequestOptions{Method: http.MethodPost, Stateful: true})
			if err == nil {
				t.Error("a refused write succeeded")
			}
		}()
	}
	wg.Wait()
	if n := f.failedLogons.Load(); n != 1 {
		t.Errorf("%d failed logons, want 1: the others were waiting", n)
	}
}

// The refusal ends with the process: a new client with the right password
// works, and an old one stays stopped even when the password would now be good.
func TestRestartWithTheRightPasswordRecovers(t *testing.T) {
	f := newLogonFake(t, "good", 0)
	old := f.client("bad")
	if query(old) == nil {
		t.Fatal("the bad password was accepted")
	}
	if err := query(f.client("good")); err != nil {
		t.Errorf("after a restart with the right password: %v", err)
	}
	f.good.Store("bad")
	before := f.requests.Load()
	if err := query(old); !heldBack(err) || f.requests.Load() != before {
		t.Errorf("the old process: error %v, %d new requests; want it stopped", err, f.requests.Load()-before)
	}
}

// A 401 that belongs to one URL is remembered like any other; a 403 or a 404 is
// not a refused password.
func TestOnlyA401IsARefusedPassword(t *testing.T) {
	for status, refused := range map[int]bool{401: true, 403: false, 404: false, 500: false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		c := NewClient(srv.URL, "testuser", "pw", WithClient("001"))
		_, _ = c.transport.Request(context.Background(), "/sap/bc/adt/x", nil)
		if got := c.LogonRefused() != nil; got != refused {
			t.Errorf("status %d: refused = %v, want %v", status, got, refused)
		}
		srv.Close()
	}
}

// ADT is asked before every upgrade, so a password that is wrong, or was changed
// after it had worked, costs one failed logon and no upgrade.
func TestWebSocketAsksADTFirst(t *testing.T) {
	for _, worked := range []bool{false, true} {
		f := newLogonFake(t, "good", 0)
		c := f.client("good")
		if worked {
			if err := query(c); err != nil {
				t.Fatal(err)
			}
		}
		f.good.Store("changed")
		err := c.NewAMDPWebSocketClient().Connect(context.Background())
		if err == nil || !strings.Contains(err.Error(), "authentication failed (401)") {
			t.Errorf("worked before %v: error = %v", worked, err)
		}
		if n, up := f.failedLogons.Load(), f.upgrades.Load(); n != 1 || up != 0 || c.LogonRefused() == nil {
			t.Errorf("worked before %v: %d failed logons, %d upgrades, refused %v; want 1, 0 and remembered", worked, n, up, c.LogonRefused())
		}
	}
}

// When ADT cannot be asked, the password does not go to the upgrade.
func TestWebSocketNotOpenedWhenADTIsDown(t *testing.T) {
	var upgrades atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/zadt_vsp") {
			upgrades.Add(1)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "testuser", "pw", WithClient("001"))
	if err := c.NewDebugWebSocketClient().Connect(context.Background()); err == nil || upgrades.Load() != 0 {
		t.Errorf("error %v, %d upgrades; want an error and none", err, upgrades.Load())
	}
}

// ADT answers 404, which proves nothing about the password: the upgrade is
// tried once, and its 401 is remembered as a refused password.
func TestWebSocketUpgrade401AfterADT404(t *testing.T) {
	c, upgrades, requests := upgrade401After(t, http.StatusNotFound)
	if upgrades.Load() != 1 || c.LogonRefused() == nil {
		t.Errorf("%d upgrades, refused %v; want 1 and remembered", upgrades.Load(), c.LogonRefused())
	}
	before := requests.Load()
	if err := query(c); !heldBack(err) || requests.Load() != before {
		t.Errorf("a query after it: %v, %d new requests", err, requests.Load()-before)
	}
}

// ADT answers 403: the user got in and may not use ADT. The upgrade's 401 is
// not about the password, and nothing is stopped.
func TestWebSocketUpgrade401AfterADT403(t *testing.T) {
	c, upgrades, _ := upgrade401After(t, http.StatusForbidden)
	if upgrades.Load() != 2 || c.LogonRefused() != nil {
		t.Errorf("%d upgrades, refused %v; want 2 and not refused", upgrades.Load(), c.LogonRefused())
	}
}

// While an object is locked, opening a WebSocket sends ADT nothing: a request
// without the stateful marker could end the session the lock lives in.
func TestWebSocketDoesNotProbeWhileALockIsHeld(t *testing.T) {
	f := newLogonFake(t, "good", 0)
	c := f.client("good")
	c.noteLockOpened("handle")
	_ = c.NewDebugWebSocketClient().Connect(context.Background()) // the fake never upgrades
	if n, up := f.requests.Load(), f.upgrades.Load(); n != 1 || up != 1 {
		t.Errorf("%d requests, %d upgrades; want the upgrade only", n, up)
	}
}

// While an object is locked, a 401 on the upgrade does not send the password a
// second time, and it does not stop ADT: the object must still be unlocked. A
// password that ADT refused meanwhile is not sent to the upgrade at all.
func TestWebSocketUpgrade401WhileALockIsHeld(t *testing.T) {
	f := newLogonFake(t, "good", 0)
	c := f.client("bad")
	c.noteLockOpened("handle")
	err := c.NewDebugWebSocketClient().Connect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "while an object is locked") {
		t.Errorf("error = %v", err)
	}
	if n := f.requests.Load(); n != 1 || c.LogonRefused() != nil {
		t.Errorf("%d requests, refused %v; want the upgrade only, and ADT not stopped", n, c.LogonRefused())
	}
	if err := c.NewAMDPWebSocketClient().Connect(context.Background()); err == nil || f.requests.Load() != 1 {
		t.Errorf("another WebSocket: error = %v, %d requests in all; want it held back", err, f.requests.Load())
	}

	c.noteLockClosed("handle")
	f.good.Store("bad")
	_ = c.NewDebugWebSocketClient().Connect(context.Background()) // ADT accepts the password now
	c.noteLockOpened("handle")
	ups := f.upgrades.Load()
	_ = c.NewDebugWebSocketClient().Connect(context.Background())
	if f.upgrades.Load() != ups+1 {
		t.Error("held back although ADT has accepted the password since")
	}

	f.good.Store("changed")
	_ = query(c)
	before := f.requests.Load()
	if err := c.NewDebugWebSocketClient().Connect(context.Background()); !heldBack(err) || f.requests.Load() != before {
		t.Errorf("after ADT's 401: error = %v, %d new requests; want it held back", err, f.requests.Load()-before)
	}
}

// upgrade401After opens a WebSocket on a system whose ADT answers status and
// whose upgrade answers 401.
func upgrade401After(t *testing.T, status int) (c *Client, upgrades, requests *atomic.Int64) {
	t.Helper()
	upgrades, requests = &atomic.Int64{}, &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if strings.Contains(r.URL.Path, "/zadt_vsp") {
			upgrades.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	c = NewClient(srv.URL, "testuser", "pw", WithClient("001"))
	if err := c.NewDebugWebSocketClient().Connect(context.Background()); err == nil {
		t.Fatal("the fake never upgrades")
	}
	return c, upgrades, requests
}

// A system that answers 401 to basic auth on the upgrade, whatever the
// password: the 401 is not taken for a refused password, and the session is
// opened over plain HTTP as before. When another request is refused while the
// upgrade is under way, the password is not sent again.
func TestWebSocketUpgrade401WithAGoodPassword(t *testing.T) {
	for _, refusedMeanwhile := range []bool{false, true} {
		var c *Client
		var upgrades, plain atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/zadt_vsp"):
				upgrades.Add(1)
				if refusedMeanwhile {
					c.transport.basic.note("testuser", http.StatusUnauthorized)
				}
				w.WriteHeader(http.StatusUnauthorized)
			case strings.Contains(r.URL.Path, "/core/discovery"):
				if r.Header.Get("X-CSRF-Token") == "" {
					plain.Add(1) // the fallback asks for a session, not for a token
				}
				w.Header().Set("X-CSRF-Token", "tok")
			default:
				_, _ = w.Write([]byte(`<tableData/>`))
			}
		}))
		c = NewClient(srv.URL, "testuser", "pw", WithClient("001"))
		if err := c.NewAMDPWebSocketClient().Connect(context.Background()); err == nil {
			t.Fatal("the fake never upgrades")
		}
		wantUpgrades, wantPlain := int64(2), int64(1) // with the password, then with the session
		if refusedMeanwhile {
			wantUpgrades, wantPlain = 1, 0
		}
		if upgrades.Load() != wantUpgrades || plain.Load() != wantPlain {
			t.Errorf("refused meanwhile %v: %d upgrades, %d plain logons; want %d and %d",
				refusedMeanwhile, upgrades.Load(), plain.Load(), wantUpgrades, wantPlain)
		}
		if got := c.LogonRefused() != nil; got != refusedMeanwhile {
			t.Errorf("refused meanwhile %v: refused = %v", refusedMeanwhile, got)
		}
		srv.Close()
	}
}
