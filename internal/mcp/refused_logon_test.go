package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/oisee/vibing-steampunk/pkg/adt"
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
