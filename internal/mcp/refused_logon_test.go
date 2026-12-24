package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	openrfc "github.com/oisee/open-rfc-go/rfc"

	"github.com/oisee/vibing-steampunk/pkg/adt"
	"github.com/oisee/vibing-steampunk/pkg/saprfc"
)

// heldBack reports whether err is a logon that was not sent after a refusal.
func heldBack(err error) bool {
	var refused *adt.LogonRefusedError
	return errors.As(err, &refused)
}

// After ADT refused the password, nothing dials the RFC gateway with it: no
// RFC action, no shared connection and no logon check. Another password may.
func TestRefusedPasswordIsNotSentOverRFC(t *testing.T) {
	sap, seen := statusFake(t, http.StatusUnauthorized)
	s := rfcTestServer(t, false)
	s.config.BaseURL = sap.URL
	s.config.StartupEnviron = []string{"SAP_USER=" + s.config.Username, "SAP_PASSWORD=" + s.config.Password, "SAP_CLIENT=001"}
	s.adtClient = adt.NewClient(sap.URL, s.config.Username, s.config.Password, adt.WithClient("001"))
	port, dials := fakeGateway(t)
	params := rfcParams(t, port, nil)

	if _, err := s.adtClient.RunQuery(context.Background(), "SELECT mandt FROM t000", 1); err == nil {
		t.Fatal("the fake refuses every logon")
	}
	for _, op := range []string{"ping", "info"} {
		params["op"] = op
		if _, _, err := s.routeRFCAction(context.Background(), "rfc", "", "", params); !heldBack(err) {
			t.Errorf("%s: error = %v, want the refused logon", op, err)
		}
	}
	res, _, err := s.routeRFCAction(context.Background(), "rfc", "", "", map[string]any{"op": "info", "verify_login": true})
	if err != nil || toolResultText(t, res) != `{"reason":"not_started"}` {
		t.Errorf("logon check: %v, %v; want not_started", res, err)
	}
	wantDiagnosis(t, res, "")
	if n := dials(); n != 0 {
		t.Errorf("the gateway was dialled %d times", n)
	}
	if n := len(seen()); n != 1 {
		t.Errorf("SAP saw %d ADT requests, want 1", n)
	}

	t.Setenv("VSP_OWN_RFC_PASSWORD", "another")
	writeOwnEntry(t, sap.URL, "001", port, `, "rfc_user": "RFCUSER"`)
	params["op"] = "ping"
	if _, _, err := s.routeRFCAction(context.Background(), "rfc", "", "", params); heldBack(err) || dials() == 0 {
		t.Errorf("another RFC logon was held back too: %v", err)
	}
}

// refuseRFC makes every RFC logon fail with err, under the guard as open-rfc-go
// runs it, and counts the logons that were sent.
func refuseRFC(t *testing.T, err error) *int {
	t.Helper()
	n := 0
	logon := func() error { n++; return err }
	orig := openRFC
	openRFC = func(_ context.Context, p saprfc.Params) (*openrfc.Client, error) {
		if p.LogonGuard != nil {
			return nil, p.LogonGuard(logon)
		}
		return nil, logon()
	}
	t.Cleanup(func() { openRFC = orig })
	return &n
}

// openADT is a server whose ADT answers every logon; requests counts what
// ADT is sent.
func openADT(t *testing.T) (s *Server, requests *atomic.Int64) {
	t.Helper()
	requests = &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("X-CSRF-Token", "tok")
		_, _ = w.Write([]byte(`<tableData/>`))
	}))
	t.Cleanup(srv.Close)
	s = rfcTestServer(t, false)
	s.config.BaseURL = srv.URL
	s.config.StartupEnviron = []string{"SAP_USER=" + s.config.Username, "SAP_PASSWORD=" + s.config.Password, "SAP_CLIENT=001"}
	s.adtClient = adt.NewClient(srv.URL, s.config.Username, s.config.Password, adt.WithClient("001"))
	return s, requests
}

// The server's own password, refused over RFC first, is not sent again: not
// over RFC, not to ADT, and not by the debugger, which goes on to HTTPS when
// RFC fails.
func TestPasswordRefusedOverRFCStopsEverything(t *testing.T) {
	refusal := fmt.Errorf("open: %w", &openrfc.LogonError{MessageClass: "00", MessageNumber: "152"})
	ctx := context.Background()
	ping := map[string]any{"op": "ping"}
	for name, first := range map[string]func(s *Server){
		"rfc call": func(s *Server) { _, _, _ = s.routeRFCAction(ctx, "rfc", "", "", ping) },
		"debugger": func(s *Server) { _, _ = s.debugger(ctx) },
		"logon check": func(s *Server) {
			orig := verifyLogin
			defer func() { verifyLogin = orig }()
			verifyLogin = func(ctx context.Context, p saprfc.Params) saprfc.VerifyResult {
				_, _ = openRFC(ctx, p)
				return saprfc.VerifyResult{Reason: "credentials"}
			}
			_, _, _ = s.routeRFCAction(ctx, "rfc", "", "", map[string]any{"op": "info", "verify_login": true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, requests := openADT(t)
			logons := refuseRFC(t, refusal)
			first(s)
			if s.adtClient.LogonRefused() == nil {
				t.Fatal("the refusal is not remembered")
			}

			if _, _, err := s.routeRFCAction(ctx, "rfc", "", "", ping); !heldBack(err) {
				t.Errorf("rfc: error = %v, want the refused logon", err)
			}
			if _, err := s.adtClient.RunQuery(ctx, "SELECT mandt FROM t000", 1); !heldBack(err) {
				t.Errorf("query: error = %v, want the refused logon", err)
			}
			res, _, _ := s.routeRFCAction(ctx, "rfc", "", "", map[string]any{"op": "info", "verify_login": true})
			if got := toolResultText(t, res); got != `{"reason":"not_started"}` {
				t.Errorf("logon check: %s, want not_started", got)
			}
			wantDiagnosis(t, res, "")
			if *logons != 1 || requests.Load() != 0 {
				t.Errorf("%d RFC logons, %d ADT requests; want 1 and none", *logons, requests.Load())
			}
		})
	}
}

// A connection opened while the password was good keeps its guard: after ADT
// has refused the password, the pool does not log on again with it.
func TestOpenRFCConnectionDoesNotLogOnAgainAfterADTs401(t *testing.T) {
	sap, _ := statusFake(t, http.StatusUnauthorized)
	s := rfcTestServer(t, false)
	s.config.BaseURL = sap.URL
	s.adtClient = adt.NewClient(sap.URL, s.config.Username, s.config.Password, adt.WithClient("001"))
	var guard func(func() error) error
	orig := openRFC
	defer func() { openRFC = orig }()
	openRFC = func(_ context.Context, p saprfc.Params) (*openrfc.Client, error) {
		guard = p.LogonGuard
		return nil, nil
	}
	if _, err := s.dialRFC(context.Background(), nil); err != nil || guard == nil {
		t.Fatalf("dial: %v, guard set: %v", err, guard != nil)
	}
	logons := 0
	logon := func() error { logons++; return nil }
	if err := guard(logon); err != nil || logons != 1 {
		t.Fatalf("before the 401: %v, %d logons", err, logons)
	}
	_, _ = s.adtClient.RunQuery(context.Background(), "SELECT mandt FROM t000", 1)
	if err := guard(logon); !heldBack(err) || logons != 1 {
		t.Errorf("after the 401: error = %v, %d logons; want it held back", err, logons)
	}
}

// Only the server's own password is remembered, and only when SAP refused the
// password: not another RFC user or password, a locked user, a reply that did
// not decode or a gateway that is down.
func TestOtherRFCFailuresStopNothing(t *testing.T) {
	own := &openrfc.LogonError{MessageClass: "00", MessageNumber: "152"}
	for name, tc := range map[string]struct {
		err    error
		extra  string
		params map[string]any
	}{
		"another RFC user":     {err: own, extra: `, "rfc_user": "RFCUSER", "rfc_password": "another"`},
		"another RFC password": {err: own, extra: `, "rfc_password": "another"`},
		"user of the call":     {err: own, params: map[string]any{"user": "OTHERUSER"}},
		"locked user":          {err: &openrfc.LogonError{MessageClass: "00", MessageNumber: "158"}},
		"not decoded":          {err: &openrfc.LogonError{UndecodedRule: "error-preamble"}},
		"gateway down":         {err: openrfc.ErrTransport},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := openADT(t)
			writeOwnEntry(t, s.config.BaseURL, "001", 3399, tc.extra)
			logons := refuseRFC(t, tc.err)
			params := map[string]any{"op": "ping"}
			for k, v := range tc.params {
				params[k] = v
			}
			if _, _, err := s.routeRFCAction(context.Background(), "rfc", "", "", params); err == nil || *logons != 1 {
				t.Fatalf("error = %v, %d RFC logons; want one that failed", err, *logons)
			}
			if _, err := s.adtClient.RunQuery(context.Background(), "SELECT mandt FROM t000", 1); err != nil {
				t.Errorf("ADT was stopped: %v", err)
			}
		})
	}
}

// The debugger's own connection stops with the server's.
func TestRefusedPasswordStopsTheDebugSession(t *testing.T) {
	sap, seen := statusFake(t, http.StatusUnauthorized)
	s := NewServer(&Config{BaseURL: sap.URL, Username: "TESTUSER", Password: "secret", Client: "001", Mode: "expert"})
	_, transport, err := s.statefulADTSession()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.Request(context.Background(), "/sap/bc/adt/debugger", nil); err == nil {
		t.Fatal("the fake refuses every logon")
	}
	if s.adtClient.LogonRefused() == nil {
		t.Error("the server's client does not know of the debugger's 401")
	}
	_, _ = s.adtClient.RunQuery(context.Background(), "SELECT mandt FROM t000", 1)
	if n := len(seen()); n != 1 {
		t.Errorf("SAP saw %d requests, want 1", n)
	}
}

// RunQuery held back after a 401 says so in structuredContent.
func TestRunQueryHeldBackSaysRefusedAndNotSent(t *testing.T) {
	sap, seen := statusFake(t, http.StatusUnauthorized)
	s := NewServer(&Config{BaseURL: sap.URL, Username: "TESTUSER", Password: "secret", Client: "001", Mode: "expert"})
	for i := range 3 {
		raw := s.mcpServer.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call",
			"params":{"name":"RunQuery","arguments":{"sql_query":"SELECT mandt FROM t000"}}}`))
		data, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		if out := string(data); !strings.Contains(out, `"auth":"refused","operation":"not_sent"`) || !strings.Contains(out, "authentication failed (401)") {
			t.Errorf("call %d: %s", i, out)
		}
	}
	if n := len(seen()); n != 1 {
		t.Errorf("SAP saw %d requests, want 1", n)
	}
}
