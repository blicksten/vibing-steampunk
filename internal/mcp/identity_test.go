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
	"github.com/oisee/vibing-steampunk/pkg/adt"
	"github.com/oisee/vibing-steampunk/pkg/saprfc"
)

// identityFake answers the system information resource as sid/client/user and
// everything else with a CSRF token, recording what it saw.
func identityFake(t *testing.T, sid, client, user string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("x-csrf-token", "AbCdEfGhIjKlMnOpQrStUv==")
		if r.URL.Path == "/sap/bc/adt/core/http/systeminformation" {
			fmt.Fprintf(w, `{"systemID":%q,"client":%q,"userName":%q}`, sid, client, user)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func pinnedServer(t *testing.T, url, pin string) *Server {
	t.Helper()
	p, err := adt.ParseIdentityPin(pin)
	if err != nil {
		t.Fatal(err)
	}
	return NewServer(&Config{BaseURL: url, Username: "DEVELOPER", Password: "x", Client: "001",
		Mode: "hyperfocused", Build: "v9.9.9", Expect: p, ExpectSource: "--expect"})
}

// SAP(action="info") shows the pin and its verdict.
func TestInfoShowsThePin(t *testing.T) {
	sap, _ := identityFake(t, "A4H", "001", "DEVELOPER")
	text := resultText(pinnedServer(t, sap.URL, "A4H.001/DEVELOPER").handleInfo(t.Context()))
	if !strings.Contains(text, "pinned       A4H.001/DEVELOPER ✓") {
		t.Errorf("a confirmed pin is not shown:\n%s", text)
	}

	other, _ := identityFake(t, "B4H", "001", "DEVELOPER")
	text = resultText(pinnedServer(t, other.URL, "A4H.001/DEVELOPER").handleInfo(t.Context()))
	if !strings.Contains(text, "pinned       A4H.001/DEVELOPER ✗") || !strings.Contains(text, "connected to B4H.001 as DEVELOPER") {
		t.Errorf("a refused pin is not shown with its reason:\n%s", text)
	}
	if !strings.Contains(text, "NOT usable") {
		t.Errorf("a refused pin still reports a usable connection:\n%s", text)
	}

	unpinned := NewServer(&Config{BaseURL: sap.URL, Username: "DEVELOPER", Password: "x", Client: "001", Mode: "hyperfocused"})
	if text := resultText(unpinned.handleInfo(t.Context())); strings.Contains(text, "pinned") {
		t.Errorf("no pin, yet the card mentions one:\n%s", text)
	}
}

// A tool that reaches SAP by another road than the ADT client — here classic
// RFC — is held to the pin before it runs.
func TestToolCallsAreRefusedWhenThePinDoesNotMatch(t *testing.T) {
	sap, seen := identityFake(t, "B4H", "001", "DEVELOPER")
	s := pinnedServer(t, sap.URL, "A4H.001/DEVELOPER")
	raw := s.mcpServer.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call",
		"params":{"name":"SAP","arguments":{"action":"rfc","params":{"op":"info"}}}}`))
	resp, ok := raw.(mcp.JSONRPCResponse)
	if !ok {
		t.Fatalf("got %T", raw)
	}
	result, ok := resp.Result.(*mcp.CallToolResult)
	if !ok {
		t.Fatalf("got result %T", resp.Result)
	}
	if !result.IsError || !strings.Contains(resultText(result), "identity pin refused") {
		t.Errorf("the call was not refused by the pin:\n%s", resultText(result))
	}
	if got := seen(); len(got) != 1 {
		t.Errorf("only the preflight may reach the system; it saw %v", got)
	}
}

// statusFake answers every request with one HTTP status, as a system without
// ADT (403 from an ICF node that does not exist) or with a wrong password (401).
func statusFake(t *testing.T, status int) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.WriteHeader(status)
		fmt.Fprint(w, "<html><h1>Service cannot be reached</h1></html>")
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func rfcCall(t *testing.T, s *Server, params string) *mcp.CallToolResult {
	t.Helper()
	raw := s.mcpServer.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call",
		"params":{"name":"SAP","arguments":{"action":"rfc","params":`+params+`}}}`))
	resp, ok := raw.(mcp.JSONRPCResponse)
	if !ok {
		t.Fatalf("got %T", raw)
	}
	result, _ := resp.Result.(*mcp.CallToolResult)
	if result == nil {
		t.Fatalf("got result %T", resp.Result)
	}
	return result
}

// On a system without ADT the preflight cannot ask who is there, but the RFC
// route holds the pin on its own connection, so an RFC call is not refused by
// the failed ADT preflight. (Here it then fails to reach a gateway, which is
// the point: it got past the preflight.)
func TestRFCGoesAheadWhenADTIsAbsent(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	sap, seen := statusFake(t, http.StatusForbidden)
	result := rfcCall(t, pinnedServer(t, sap.URL, "A4H.001/DEVELOPER"), `{"op":"ping"}`)
	if text := resultText(result); strings.Contains(text, "preflight failed") {
		t.Fatalf("the RFC call was stopped by the ADT preflight:\n%s", text)
	}
	if got := seen(); len(got) != 1 {
		t.Errorf("only the ADT preflight may reach the HTTP side; it saw %v", got)
	}
}

// When SAP refused the password over ADT, RFC is not tried with the same one:
// that would be a second failed logon toward the account lock.
func TestRFCIsRefusedWhenADTRefusedThePassword(t *testing.T) {
	sap, seen := statusFake(t, http.StatusUnauthorized)
	result := rfcCall(t, pinnedServer(t, sap.URL, "A4H.001/DEVELOPER"), `{"op":"ping"}`)
	if !result.IsError || !strings.Contains(resultText(result), "401") {
		t.Fatalf("the RFC call was not refused after the 401:\n%s", resultText(result))
	}
	if got := seen(); len(got) != 1 {
		t.Errorf("the 401 must be the only logon attempt; saw %v", got)
	}
}

// The debug session opens its own ADT connection; it carries the server's pin.
func TestDebugSessionTransportCarriesThePin(t *testing.T) {
	sap, seen := identityFake(t, "B4H", "001", "DEVELOPER")
	s := pinnedServer(t, sap.URL, "A4H.001/DEVELOPER")
	transport, err := s.statefulADTTransport()
	if err != nil {
		t.Fatal(err)
	}
	_, err = transport.Do(context.Background(), saprfc.ADTRequest{Method: "GET", URI: "/sap/bc/adt/debugger/listeners"})
	if !adt.IsIdentityMismatch(err) {
		t.Fatalf("want an identity refusal, got %v", err)
	}
	if got := seen(); len(got) != 1 {
		t.Errorf("only the preflight may reach another system; it saw %v", got)
	}
}

// verifyLoginParams is the logon check's params for rfcCall.
const verifyLoginParams = `{"op":"info","verify_login":true}`

// pinnedVerifyLoginServer is a pinned server whose start-up environment holds
// a complete logon for its own system, run from an empty directory with an
// own entry whose gateway is never dialled (verifyLogin is stubbed).
func pinnedVerifyLoginServer(t *testing.T, url string) *Server {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	s := pinnedServer(t, url, "A4H.001/DEVELOPER")
	s.config.StartupEnviron = []string{"SAP_USER=DEVELOPER", "SAP_PASSWORD=fake-secret", "SAP_CLIENT=001", "SAP_URL=" + url}
	writeOwnEntry(t, url, "001", 3399, "")
	return s
}

// A logon check under a pin sends no ADT request: identityRefusal reads only
// what the pin already holds, and nothing is stored yet.
func TestVerifyLoginSendsNoADTPreflight(t *testing.T) {
	sap, seen := identityFake(t, "A4H", "001", "DEVELOPER")
	s := pinnedVerifyLoginServer(t, sap.URL)
	got := stubVerifyLogin(t)
	result := rfcCall(t, s, verifyLoginParams)
	if result.IsError {
		t.Errorf("the logon check failed:\n%s", resultText(result))
	}
	if len(*got) != 1 {
		t.Fatalf("logon checks = %d, want 1", len(*got))
	}
	// The logon check itself holds the pin: it refuses another user or client
	// before it dials.
	if (*got)[0].Expect == nil {
		t.Error("the logon check was not given the pin")
	}
	if requests := seen(); len(requests) != 0 {
		t.Errorf("the logon check sent ADT requests: %v", requests)
	}
}

// Plain op "info" under a pin keeps the ADT preflight: exactly one request.
func TestPlainRFCInfoKeepsTheADTPreflight(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	sap, seen := identityFake(t, "A4H", "001", "DEVELOPER")
	got := stubVerifyLogin(t)
	rfcCall(t, pinnedServer(t, sap.URL, "A4H.001/DEVELOPER"), `{"op":"info"}`)
	if requests := seen(); len(requests) != 1 {
		t.Errorf("plain info must send the preflight once; it saw %v", requests)
	}
	if len(*got) != 0 {
		t.Errorf("plain info ran %d logon checks, want 0", len(*got))
	}
}

// A refusal the pin already stored (another system, or a password SAP refused
// over basic auth) gives not_started: no further ADT request, nothing dialled.
func TestVerifyLoginStoredRefusalNotStarted(t *testing.T) {
	cases := []struct {
		name      string
		fake      func(t *testing.T) (*httptest.Server, func() []string)
		diagnosis string
	}{
		{"SID mismatch", func(t *testing.T) (*httptest.Server, func() []string) {
			return identityFake(t, "B4H", "001", "DEVELOPER")
		}, `{"stage":"precheck","cause":"pin_mismatch"}`},
		{"basic-auth 401", func(t *testing.T) (*httptest.Server, func() []string) {
			return statusFake(t, http.StatusUnauthorized)
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sap, seen := tc.fake(t)
			s := pinnedVerifyLoginServer(t, sap.URL)
			if err := s.adtClient.VerifyIdentity(context.Background()); err == nil {
				t.Fatal("the preflight was not refused")
			}
			if _, _, refused := s.adtClient.IdentityStatus(); refused == nil {
				t.Fatal("no refusal stored")
			}
			before := len(seen())
			got := stubVerifyLogin(t)

			result := rfcCall(t, s, verifyLoginParams)
			if !result.IsError || resultText(result) != `{"reason":"not_started"}` {
				t.Errorf("result = %s (isError %v), want {\"reason\":\"not_started\"} as an error", resultText(result), result.IsError)
			}
			wantDiagnosis(t, result, tc.diagnosis)
			if len(*got) != 0 {
				t.Errorf("logon checks = %d, want 0", len(*got))
			}
			if requests := seen(); len(requests) != before {
				t.Errorf("ADT requests after the stored refusal: %v", requests[before:])
			}
		})
	}
}

// An RFC call that names another logon user than the pin's is refused before
// the gateway is dialled, even when the server's own ADT logon matches.
func TestRFCUserOverrideContradictingThePinIsRefused(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	sap, seen := identityFake(t, "A4H", "001", "DEVELOPER")
	s := pinnedServer(t, sap.URL, "A4H.001/DEVELOPER")
	raw := s.mcpServer.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call",
		"params":{"name":"SAP","arguments":{"action":"rfc","params":{"op":"ping","user":"OTHERUSER"}}}}`))
	resp, ok := raw.(mcp.JSONRPCResponse)
	if !ok {
		t.Fatalf("got %T", raw)
	}
	result, _ := resp.Result.(*mcp.CallToolResult)
	if result == nil || !result.IsError || !strings.Contains(resultText(result), "configured to log on as OTHERUSER") {
		t.Errorf("the RFC override was not refused by the pin:\n%s", resultText(result))
	}
	if got := seen(); len(got) != 1 {
		t.Errorf("only the ADT preflight may be sent; saw %v", got)
	}
}
