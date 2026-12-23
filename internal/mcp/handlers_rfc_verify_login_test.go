package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/oisee/vibing-steampunk/pkg/saprfc"
)

// wantDiagnosis checks structuredContent as it goes over the wire: want is its
// JSON, "" for none.
func wantDiagnosis(t *testing.T, res *mcp.CallToolResult, want string) {
	t.Helper()
	got := ""
	if res.StructuredContent != nil {
		data, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		got = string(data)
	}
	if got != want {
		t.Errorf("structuredContent = %s, want %s", got, want)
	}
}

// Only action "rfc" with op exactly "info" and verify_login the boolean true
// is a logon check; every near miss takes the ordinary RFC route.
func TestIsVerifyLoginCall(t *testing.T) {
	cases := []struct {
		name   string
		action string
		params map[string]any
		want   bool
	}{
		{"exact", "rfc", map[string]any{"op": "info", "verify_login": true}, true},
		{"action trimmed and lowercased", " RFC ", map[string]any{"op": "info", "verify_login": true}, true},
		{"verify_login false", "rfc", map[string]any{"op": "info", "verify_login": false}, false},
		{"verify_login string", "rfc", map[string]any{"op": "info", "verify_login": "true"}, false},
		{"verify_login missing", "rfc", map[string]any{"op": "info"}, false},
		{"op missing", "rfc", map[string]any{"verify_login": true}, false},
		{"op empty", "rfc", map[string]any{"op": "", "verify_login": true}, false},
		{"op upper case", "rfc", map[string]any{"op": "INFO", "verify_login": true}, false},
		{"op padded", "rfc", map[string]any{"op": " info ", "verify_login": true}, false},
		{"op not a string", "rfc", map[string]any{"op": float64(1), "verify_login": true}, false},
		{"other op", "rfc", map[string]any{"op": "ping", "verify_login": true}, false},
		{"other action", "query", map[string]any{"op": "info", "verify_login": true}, false},
		{"nil params", "rfc", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isVerifyLoginCall(tc.action, tc.params); got != tc.want {
				t.Errorf("isVerifyLoginCall(%q, %v) = %v, want %v", tc.action, tc.params, got, tc.want)
			}
		})
	}
}

// Every near miss of the logon check runs the ordinary RFC route: it opens the
// own gateway with the server's RFC logon and never reaches verifyLogin. The
// fake gateway closes each connection, so the ordinary route ends in an error.
func TestVerifyLogin_NearMissTakesOrdinaryRoute(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]any
	}{
		{"verify_login false", map[string]any{"op": "info", "verify_login": false}},
		{"verify_login string", map[string]any{"op": "info", "verify_login": "true"}},
		{"op missing", map[string]any{"verify_login": true}},
		{"op empty", map[string]any{"op": "", "verify_login": true}},
		{"op upper case", map[string]any{"op": "INFO", "verify_login": true}},
		{"op padded", map[string]any{"op": " info ", "verify_login": true}},
		{"op not a string", map[string]any{"op": float64(1), "verify_login": true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := rfcTestServer(t, false)
			s.config.StartupEnviron = verifyLoginStartup
			port, dials := fakeGateway(t)
			params := rfcParams(t, port, tc.params)
			got := stubVerifyLogin(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			_, handled, err := s.routeRFCAction(ctx, "rfc", "", "", params)
			if !handled {
				t.Fatal("rfc action not handled")
			}
			if len(*got) != 0 {
				t.Errorf("logon checks = %d, want 0", len(*got))
			}
			if err == nil {
				t.Error("err = nil, want the ordinary route's gateway error")
			}
			if n := dials(); n < 1 {
				t.Errorf("gateway dialled %d times, want at least 1", n)
			}
		})
	}
}

// A logon check goes only to the server's own system: any host, sysnr, port
// or user param gives not_started and the gateway is never dialled. The key
// alone counts, even with an empty value. The start-up logon is complete, so
// without the key the same call dials (TestVerifyLogin_StartupEnvironOnly).
func TestVerifyLogin_DestinationParamRefusedBeforeDial(t *testing.T) {
	cases := []struct {
		name  string
		key   string
		value any
	}{
		{"host", "host", "127.0.0.1"},
		{"sysnr", "sysnr", "00"},
		{"port", "port", float64(3300)},
		{"user", "user", "TESTUSER"},
		{"empty user", "user", ""},
		{"empty host", "host", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := rfcTestServer(t, false)
			s.config.StartupEnviron = verifyLoginStartup
			port, dials := fakeGateway(t)
			params := rfcParams(t, port, map[string]any{"op": "info", "verify_login": true, tc.key: tc.value})

			res, handled, err := s.routeRFCAction(context.Background(), "rfc", "", "", params)
			if !handled || err != nil {
				t.Fatalf("handled=%v err=%v, want handled with no error", handled, err)
			}
			if !res.IsError {
				t.Error("IsError = false, want true")
			}
			if got := toolResultText(t, res); got != `{"reason":"not_started"}` {
				t.Errorf("text = %s, want {\"reason\":\"not_started\"}", got)
			}
			wantDiagnosis(t, res, `{"stage":"precheck","cause":"settings_mismatch"}`)
			if n := dials(); n != 0 {
				t.Errorf("gateway dialled %d times, want 0", n)
			}
		})
	}
}

// The logon comes from the start-up environment only: complete values there
// dial the own gateway once; a missing one, or one only in the live process
// environment (as .env would add it), dials nothing.
func TestVerifyLogin_StartupEnvironOnly(t *testing.T) {
	full := []string{"SAP_USER=TESTUSER", "SAP_PASSWORD=fake-secret", "SAP_CLIENT=001", "SAP_URL=http://127.0.0.1:1"}
	cases := []struct {
		name    string
		environ []string
		live    map[string]string
		want    int64
		cause   string
	}{
		{"complete", full, nil, 1, ""},
		{"no SAP_CLIENT", full[:2], nil, 0, "missing_settings"},
		{"SAP_CLIENT only from .env", full[:2], map[string]string{"SAP_CLIENT": "001"}, 0, "missing_settings"},
		{"other client", []string{full[0], full[1], "SAP_CLIENT=002"}, nil, 0, "settings_mismatch"},
		{"other URL", []string{full[0], full[1], full[2], "SAP_URL=http://other.example:1"}, nil, 0, "settings_mismatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := rfcTestServer(t, false)
			s.config.StartupEnviron = tc.environ
			for k, v := range tc.live {
				t.Setenv(k, v)
			}
			port, dials := fakeGateway(t)
			params := rfcParams(t, port, map[string]any{"op": "info", "verify_login": true})

			res, handled, err := s.routeRFCAction(context.Background(), "rfc", "", "", params)
			if !handled || err != nil || res == nil {
				t.Fatalf("handled=%v err=%v res=%v, want a result", handled, err, res)
			}
			if n := dials(); n != tc.want {
				t.Errorf("gateway dialled %d times, want %d", n, tc.want)
			}
			if tc.want == 0 {
				if got := toolResultText(t, res); got != `{"reason":"not_started"}` {
					t.Errorf("text = %s, want not_started", got)
				}
				wantDiagnosis(t, res, `{"stage":"precheck","cause":"`+tc.cause+`"}`)
			}
		})
	}
}

// verifyLoginStartup is the start-up environment of the tests below.
var verifyLoginStartup = []string{"SAP_USER=TESTUSER", "SAP_PASSWORD=fake-secret", "SAP_CLIENT=001", "SAP_URL=http://127.0.0.1:1"}

// stubVerifyLogin records the parameters of every logon check instead of
// dialling, and answers each as verified.
func stubVerifyLogin(t *testing.T) *[]saprfc.Params {
	t.Helper()
	var got []saprfc.Params
	orig := verifyLogin
	verifyLogin = func(_ context.Context, p saprfc.Params) saprfc.VerifyResult {
		got = append(got, p)
		return saprfc.VerifyResult{Verified: true, SystemID: "DEV", Client: p.Client, User: p.User}
	}
	t.Cleanup(func() { verifyLogin = orig })
	return &got
}

// writeOwnEntry writes a .vsp.json whose entry "own" is this server's system
// (URL and client given) with its gateway at the fake one and extra fields.
func writeOwnEntry(t *testing.T, url, client string, port int, extra string) {
	t.Helper()
	cfg := fmt.Sprintf(`{"systems": {"own": {"url": %q, "client": %q,
	  "rfc_host": "127.0.0.1", "rfc_sysnr": "00", "rfc_port": %d%s}}}`, url, client, port, extra)
	if err := os.WriteFile(".vsp.json", []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

// wantDialledStartupLogon checks that exactly one logon check ran, with the
// start-up environment's user, password and client, on the own gateway.
func wantDialledStartupLogon(t *testing.T, got []saprfc.Params, port int) {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("logon checks = %d, want 1", len(got))
	}
	p := got[0]
	if p.User != "TESTUSER" || p.Password.Reveal() != "fake-secret" || p.Client != "001" {
		t.Errorf("dialled user=%q client=%q password from start-up env=%v, want TESTUSER/001/true",
			p.User, p.Client, p.Password.Reveal() == "fake-secret")
	}
	if p.Host != "127.0.0.1" || p.Sysnr != "00" || p.Port != port || p.Language != "E" {
		t.Errorf("dialled %s:%d sysnr %s language %q, want 127.0.0.1:%d sysnr 00 language E",
			p.Host, p.Port, p.Sysnr, p.Language, port)
	}
}

// Every other credential source holds other values: the server's own logon,
// the entry's rfc_user/rfc_password, VSP_OWN_RFC_PASSWORD, and SAP_* values
// that .env put into the live environment. Only the start-up logon is dialled.
func TestVerifyLogin_OtherCredentialsNeverDialled(t *testing.T) {
	cases := []struct {
		name  string
		extra string
		live  map[string]string
	}{
		{"rfc_user and rfc_password in .vsp.json", `, "rfc_user": "RFCUSER", "rfc_password": "file-secret"`, nil},
		{"VSP_OWN_RFC_PASSWORD", `, "rfc_user": "RFCUSER"`, map[string]string{"VSP_OWN_RFC_PASSWORD": "env-rfc-secret"}},
		{".env with other values", "", map[string]string{
			"SAP_USER": "DOTENVUSER", "SAP_PASSWORD": "hunter2", "SAP_CLIENT": "002", "SAP_URL": "http://other.example:1",
		}},
		{"all at once", `, "rfc_user": "RFCUSER", "rfc_password": "file-secret"`, map[string]string{
			"VSP_OWN_RFC_PASSWORD": "env-rfc-secret", "SAP_USER": "DOTENVUSER", "SAP_PASSWORD": "hunter2",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := rfcTestServer(t, false) // its own logon is u / p
			s.config.StartupEnviron = verifyLoginStartup
			for k, v := range tc.live {
				t.Setenv(k, v)
			}
			writeOwnEntry(t, "http://127.0.0.1:1", "001", 3399, tc.extra)
			got := stubVerifyLogin(t)

			res, handled, err := s.routeRFCAction(context.Background(), "rfc", "", "", map[string]any{"op": "info", "verify_login": true})
			if !handled || err != nil || res == nil {
				t.Fatalf("handled=%v err=%v res=%v, want a result", handled, err, res)
			}
			wantDialledStartupLogon(t, *got, 3399)
		})
	}
}

// A start-up value that is missing stays missing when .env supplies it.
func TestVerifyLogin_DotEnvNeverFillsAMissingValue(t *testing.T) {
	for i, key := range []string{"SAP_USER", "SAP_PASSWORD", "SAP_CLIENT"} {
		t.Run(key, func(t *testing.T) {
			s := rfcTestServer(t, false)
			environ := append(append([]string(nil), verifyLoginStartup[:i]...), verifyLoginStartup[i+1:]...)
			s.config.StartupEnviron = environ
			t.Setenv(key, "from-dotenv")
			port, dials := fakeGateway(t)
			params := rfcParams(t, port, map[string]any{"op": "info", "verify_login": true})

			res, _, _ := s.routeRFCAction(context.Background(), "rfc", "", "", params)
			if got := toolResultText(t, res); got != `{"reason":"not_started"}` {
				t.Errorf("text = %s, want not_started", got)
			}
			wantDiagnosis(t, res, `{"stage":"precheck","cause":"missing_settings"}`)
			if n := dials(); n != 0 {
				t.Errorf("gateway dialled %d times, want 0", n)
			}
		})
	}
}

// SAP_CLIENT or SAP_URL that disagrees with the client or URL the server got
// from --client, --url or its .vsp.json entry (named by -s) refuses before
// anything is dialled.
func TestVerifyLogin_ConflictWithConfigOrEntryNotStarted(t *testing.T) {
	cases := []struct {
		name               string
		environ            []string
		configURL, client  string
		entryURL, entryCli string
	}{
		{"SAP_CLIENT against --client", []string{"SAP_USER=TESTUSER", "SAP_PASSWORD=fake-secret", "SAP_CLIENT=001"},
			"http://127.0.0.1:1", "002", "http://127.0.0.1:1", "002"},
		{"SAP_URL against --url", verifyLoginStartup,
			"http://127.0.0.1:2", "001", "http://127.0.0.1:2", "001"},
		{"entry client against SAP_CLIENT and --client", verifyLoginStartup,
			"http://127.0.0.1:1", "001", "http://127.0.0.1:1", "002"},
		{"entry URL against SAP_URL and --url", verifyLoginStartup,
			"http://127.0.0.1:1", "001", "http://other.example:1", "001"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := rfcTestServer(t, false)
			s.config.StartupEnviron = tc.environ
			s.config.BaseURL, s.config.Client, s.config.SystemName = tc.configURL, tc.client, "own"
			port, dials := fakeGateway(t)
			writeOwnEntry(t, tc.entryURL, tc.entryCli, port, "")

			res, handled, err := s.routeRFCAction(context.Background(), "rfc", "", "", map[string]any{"op": "info", "verify_login": true})
			if !handled || err != nil {
				t.Fatalf("handled=%v err=%v, want handled with no error", handled, err)
			}
			if got := toolResultText(t, res); got != `{"reason":"not_started"}` {
				t.Errorf("text = %s, want not_started", got)
			}
			wantDiagnosis(t, res, `{"stage":"precheck","cause":"settings_mismatch"}`)
			if n := dials(); n != 0 {
				t.Errorf("gateway dialled %d times, want 0", n)
			}
		})
	}
}

// The password never goes to a gateway guessed from the URL: not when
// .vsp.json cannot be read, and not when ADT goes through a transport command
// and no rfc_host is set. The last case is the control.
func TestVerifyLogin_NoGuessedGateway(t *testing.T) {
	cases := []struct {
		name         string
		vspJSON      string
		transportCmd []string
		want         int
		diagnosis    string
	}{
		{"broken .vsp.json", `{"systems": {`, nil, 0, `{"stage":"precheck","cause":"config_unreadable"}`},
		{"transport command without rfc_host", "", []string{"helper"}, 0, `{"stage":"precheck","cause":"missing_settings"}`},
		{"no .vsp.json", "", nil, 1, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := rfcTestServer(t, false)
			s.config.StartupEnviron = verifyLoginStartup
			s.config.TransportCmd = tc.transportCmd
			if tc.vspJSON != "" {
				if err := os.WriteFile(".vsp.json", []byte(tc.vspJSON), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got := stubVerifyLogin(t)

			res, handled, err := s.routeRFCAction(context.Background(), "rfc", "", "", map[string]any{"op": "info", "verify_login": true})
			if !handled || err != nil || res == nil {
				t.Fatalf("handled=%v err=%v res=%v, want a result", handled, err, res)
			}
			if len(*got) != tc.want {
				t.Errorf("logon checks = %d, want %d", len(*got), tc.want)
			}
			if text := toolResultText(t, res); tc.want == 0 && text != `{"reason":"not_started"}` {
				t.Errorf("text = %s, want not_started", text)
			}
			wantDiagnosis(t, res, tc.diagnosis)
		})
	}
}

// With no ordinary RFC credentials anywhere (no server logon, no rfc_user or
// rfc_password, no VSP_OWN_RFC_PASSWORD, no live SAP_*), the logon check still
// dials, with the start-up environment's values.
func TestVerifyLogin_NoOrdinaryRFCCredentialsStillDials(t *testing.T) {
	for _, key := range []string{"SAP_USER", "SAP_PASSWORD", "SAP_CLIENT", "SAP_URL", "VSP_OWN_RFC_PASSWORD"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	s := rfcTestServer(t, false)
	s.config.Username, s.config.Password = "", ""
	s.config.StartupEnviron = verifyLoginStartup
	port, dials := fakeGateway(t)
	writeOwnEntry(t, "http://127.0.0.1:1", "001", port, "")

	t.Run("parameters", func(t *testing.T) {
		got := stubVerifyLogin(t)
		if _, _, err := s.routeRFCAction(context.Background(), "rfc", "", "", map[string]any{"op": "info", "verify_login": true}); err != nil {
			t.Fatal(err)
		}
		wantDialledStartupLogon(t, *got, port)
	})
	t.Run("gateway", func(t *testing.T) {
		if _, _, err := s.routeRFCAction(context.Background(), "rfc", "", "", map[string]any{"op": "info", "verify_login": true}); err != nil {
			t.Fatal(err)
		}
		if n := dials(); n != 1 {
			t.Errorf("gateway dialled %d times, want 1", n)
		}
	})
}

// captureStderr returns what run writes to os.Stderr and the log package.
func captureStderr(t *testing.T, run func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStderr, origLog := os.Stderr, log.Writer()
	os.Stderr = w
	log.SetOutput(w)
	captured := make(chan []byte)
	go func() {
		data, _ := io.ReadAll(r)
		captured <- data
	}()
	run()
	os.Stderr = origStderr
	log.SetOutput(origLog)
	_ = w.Close()
	stderr := <-captured
	_ = r.Close()
	return string(stderr)
}

// An unknown result writes one line to stderr; its detail is not in the answer.
// Any other result writes nothing.
func TestVerifyLogin_LogLineForUnknownOnly(t *testing.T) {
	undecoded := saprfc.VerifyResult{Reason: "unknown", Diagnosis: saprfc.Diagnosis{Stage: "logon", Cause: "undecoded_reply"}, Detail: "rule x, fields 0x0402/44"}
	for _, tc := range []struct {
		name       string
		outcome    saprfc.VerifyResult
		want, diag string
	}{
		{"unknown", undecoded, "[RFC] logon check: stage=logon cause=undecoded_reply: rule x, fields 0x0402/44\n", `{"stage":"logon","cause":"undecoded_reply"}`},
		{"not_started", saprfc.NotStarted("connect", "connect_failed"), "", `{"stage":"connect","cause":"connect_failed"}`},
		{"credentials", saprfc.VerifyResult{Reason: "credentials"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := rfcTestServer(t, false)
			s.config.StartupEnviron = verifyLoginStartup
			writeOwnEntry(t, "http://127.0.0.1:1", "001", 3399, "")
			orig := verifyLogin
			verifyLogin = func(context.Context, saprfc.Params) saprfc.VerifyResult {
				return tc.outcome
			}
			t.Cleanup(func() { verifyLogin = orig })

			var res *mcp.CallToolResult
			stderr := captureStderr(t, func() {
				res, _, _ = s.routeRFCAction(context.Background(), "rfc", "", "", map[string]any{"op": "info", "verify_login": true})
			})
			if stderr != tc.want {
				t.Errorf("stderr = %q, want %q", stderr, tc.want)
			}
			if got, want := toolResultText(t, res), `{"reason":"`+tc.outcome.Reason+`"}`; got != want {
				t.Errorf("text = %s, want %s", got, want)
			}
			wantDiagnosis(t, res, tc.diag)
		})
	}
}

// A logon check through the MCP SAP tool, with VSP_DEBUG=true, never shows the
// password: neither in the JSON-RPC response nor on stderr (os.Stderr and the
// log package). The check is real: it dials the fake gateway once.
func TestVerifyLogin_PasswordNeverInResultOrStderr(t *testing.T) {
	const password = "Fake-Pw-7Q2xZ9-verify-login"
	t.Setenv("VSP_DEBUG", "true")
	s := rfcTestServer(t, false)
	s.config.StartupEnviron = []string{"SAP_USER=TESTUSER", "SAP_PASSWORD=" + password, "SAP_CLIENT=001", "SAP_URL=http://127.0.0.1:1"}
	port, dials := fakeGateway(t)
	rfcParams(t, port, nil)

	var raw any
	stderr := captureStderr(t, func() {
		raw = s.mcpServer.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call",
			"params":{"name":"SAP","arguments":{"action":"rfc","params":{"op":"info","verify_login":true}}}}`))
	})

	response, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if n := dials(); n != 1 {
		t.Errorf("gateway dialled %d times, want 1", n)
	}
	if !strings.Contains(string(response), `\"reason\"`) {
		t.Errorf("response is not a logon check result: %s", response)
	}
	basic := base64.StdEncoding.EncodeToString([]byte("TESTUSER:" + password))
	for _, secret := range []string{password, basic} {
		if strings.Contains(string(response), secret) {
			t.Error("the password is in the JSON-RPC response")
		}
		if strings.Contains(stderr, secret) {
			t.Error("the password is on stderr")
		}
	}
}

// tools/list declares the logon check at the root of the SAP tool's input
// schema, beside type and properties, and not as a property.
func TestVerifyLogin_MarkerAtSchemaRoot(t *testing.T) {
	s := rfcTestServer(t, false)
	raw := s.mcpServer.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Result.Tools {
		if tool.Name != "SAP" {
			continue
		}
		if got, ok := tool.InputSchema["x-vsp-rfc-login"].(bool); !ok || !got {
			t.Errorf("inputSchema[x-vsp-rfc-login] = %v, want true", tool.InputSchema["x-vsp-rfc-login"])
		}
		props, _ := tool.InputSchema["properties"].(map[string]any)
		if _, ok := props["x-vsp-rfc-login"]; ok {
			t.Error("x-vsp-rfc-login is a property, want it only at the schema root")
		}
		return
	}
	t.Fatal("tools/list has no SAP tool")
}

// One verify_login call through the MCP SAP tool runs one logon check, and
// that check dials the own gateway exactly once. The check is the real
// saprfc.VerifyLogin; the fake gateway closes the connection, so no function
// call follows the dial.
func TestVerifyLogin_SAPToolDialsOnce(t *testing.T) {
	s := rfcTestServer(t, false)
	s.config.StartupEnviron = verifyLoginStartup
	port, dials := fakeGateway(t)
	rfcParams(t, port, nil)
	var checks int
	orig := verifyLogin
	verifyLogin = func(ctx context.Context, p saprfc.Params) saprfc.VerifyResult {
		checks++
		return orig(ctx, p)
	}
	t.Cleanup(func() { verifyLogin = orig })

	raw := s.mcpServer.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call",
		"params":{"name":"SAP","arguments":{"action":"rfc","params":{"op":"info","verify_login":true}}}}`))
	response, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if checks != 1 {
		t.Errorf("logon checks = %d, want 1", checks)
	}
	if n := dials(); n != 1 {
		t.Errorf("gateway dialled %d times, want 1", n)
	}
	if !strings.Contains(string(response), `\"reason\"`) {
		t.Errorf("response is not a logon check result: %s", response)
	}
}

// Every outcome of a logon check is one text block of compact JSON: the
// logon on success, only the reason otherwise, and an error result unless
// the logon was verified.
func TestVerifyLogin_ResponseGolden(t *testing.T) {
	cases := []struct {
		name    string
		outcome saprfc.VerifyResult
		want    string
		isError bool
		diag    string
	}{
		{"verified", saprfc.VerifyResult{Verified: true, SystemID: "DEV", Client: "001", User: "TESTUSER"},
			`{"verified":true,"systemId":"DEV","client":"001","user":"TESTUSER"}`, false, ""},
		{"not_started", saprfc.NotStarted("precheck", "unsupported_password_format"), `{"reason":"not_started"}`, true,
			`{"stage":"precheck","cause":"unsupported_password_format"}`},
		{"credentials", saprfc.VerifyResult{Reason: "credentials"}, `{"reason":"credentials"}`, true, ""},
		{"unknown", saprfc.VerifyResult{Reason: "unknown", Diagnosis: saprfc.Diagnosis{Stage: "logon", Cause: "sap_message", Message: "00 158"}},
			`{"reason":"unknown"}`, true, `{"stage":"logon","cause":"sap_message","message":"00 158"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := rfcTestServer(t, false)
			s.config.StartupEnviron = verifyLoginStartup
			writeOwnEntry(t, "http://127.0.0.1:1", "001", 3399, "")
			orig := verifyLogin
			verifyLogin = func(context.Context, saprfc.Params) saprfc.VerifyResult { return tc.outcome }
			t.Cleanup(func() { verifyLogin = orig })

			res, handled, err := s.routeRFCAction(context.Background(), "rfc", "", "", map[string]any{"op": "info", "verify_login": true})
			if !handled || err != nil || res == nil {
				t.Fatalf("handled=%v err=%v res=%v, want a result", handled, err, res)
			}
			if len(res.Content) != 1 {
				t.Fatalf("content blocks = %d, want 1", len(res.Content))
			}
			text, ok := res.Content[0].(mcp.TextContent)
			if !ok {
				t.Fatalf("content = %T, want text", res.Content[0])
			}
			if text.Text != tc.want {
				t.Errorf("text = %s, want %s", text.Text, tc.want)
			}
			if res.IsError != tc.isError {
				t.Errorf("IsError = %v, want %v", res.IsError, tc.isError)
			}
			wantDiagnosis(t, res, tc.diag)
		})
	}
}
