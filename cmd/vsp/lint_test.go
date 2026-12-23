package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"

	"github.com/oisee/vibing-steampunk/pkg/lint"
)

// stubLint replaces the program for one test and records each input.
func stubLint(t *testing.T, res *lint.Result, err error) *[]lint.Input {
	t.Helper()
	var calls []lint.Input
	old := lintCLIRun
	lintCLIRun = func(_ context.Context, in lint.Input) (*lint.Result, error) {
		calls = append(calls, in)
		return res, err
	}
	t.Cleanup(func() { lintCLIRun = old })
	return &calls
}

// stubLintRFC fails the test if the RFC read is reached.
func stubLintRFC(t *testing.T) {
	t.Helper()
	old := lintCLIReadRFC
	lintCLIReadRFC = func(*cobra.Command, string, string) (string, error) {
		t.Error("RFC read was reached")
		return "", errors.New("unexpected")
	}
	t.Cleanup(func() { lintCLIReadRFC = old })
}

// runLintCmd runs vsp lint with flags and args and returns stdout, stderr
// and the exit status the error maps to.
func runLintCmd(t *testing.T, flags map[string]string, args ...string) (string, string, int, error) {
	t.Helper()
	restoreCommandFlags(t)
	for k, v := range flags {
		if err := lintCmd.Flags().Set(k, v); err != nil {
			t.Fatalf("--%s: %v", k, err)
		}
	}
	var out, errOut bytes.Buffer
	lintCmd.SetOut(&out)
	lintCmd.SetErr(&errOut)
	t.Cleanup(func() { lintCmd.SetOut(nil); lintCmd.SetErr(nil) })
	err := runLint(lintCmd, args)
	code := 0
	if err != nil {
		var status *exitStatusError
		if !errors.As(err, &status) {
			t.Fatalf("error without an exit status: %v", err)
		}
		code = status.code
	}
	return out.String(), errOut.String(), code, err
}

func writeLintFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// --file must work with no SAP settings at all: a named system that does not
// exist would fail any attempt to resolve them.
func TestLintFileNeedsNoSAPSettings(t *testing.T) {
	oldSystemName := systemName
	systemName = "NOSUCH_DEMO_SYSTEM"
	t.Cleanup(func() { systemName = oldSystemName })
	if _, err := resolveSystemParams(lintCmd); err == nil {
		t.Fatal("positive control: resolving the settings should fail here")
	}
	stubLintRFC(t)
	calls := stubLint(t, &lint.Result{Version: "v0.0.0-test"}, nil)
	path := writeLintFile(t, "#demo#cl_x.clas.abap", "CLASS /demo/cl_x DEFINITION. ENDCLASS.")

	out, _, code, err := runLintCmd(t, map[string]string{"file": path})
	if err != nil || code != 0 {
		t.Fatalf("want exit 0, got %d (%v)", code, err)
	}
	if len(*calls) != 1 || (*calls)[0].Type != lint.Class || (*calls)[0].Name != "/DEMO/CL_X" {
		t.Fatalf("program input: %+v", *calls)
	}
	if !strings.Contains(out, "OK: no findings") {
		t.Fatalf("output: %q", out)
	}
}

func TestLintExitStatus(t *testing.T) {
	path := writeLintFile(t, "zdemo_report.prog.abap", "REPORT zdemo_report.")
	finding := lint.Finding{Rule: "obsolete_statement", Severity: "Error", Line: 1, Column: 1, EndLine: 1, EndColumn: 5, Message: "demo"}

	t.Run("0 without findings", func(t *testing.T) {
		stubLint(t, &lint.Result{Version: "v"}, nil)
		if _, _, code, _ := runLintCmd(t, map[string]string{"file": path}); code != 0 {
			t.Fatalf("want 0, got %d", code)
		}
	})
	t.Run("1 with findings", func(t *testing.T) {
		stubLint(t, &lint.Result{Version: "v", Findings: []lint.Finding{finding}}, nil)
		out, _, code, err := runLintCmd(t, map[string]string{"file": path})
		if code != 1 {
			t.Fatalf("want 1, got %d (%v)", code, err)
		}
		var status *exitStatusError
		if errors.As(err, &status) && status.err != nil {
			t.Fatalf("findings must not print an error: %v", status.err)
		}
		if !strings.Contains(out, "1:1: Error: obsolete_statement: demo") {
			t.Fatalf("output: %q", out)
		}
	})
	t.Run("2 when the program is missing", func(t *testing.T) {
		stubLint(t, nil, lint.ErrNotInstalled)
		_, _, code, err := runLintCmd(t, map[string]string{"file": path})
		if code != 2 || !errors.Is(err, lint.ErrNotInstalled) {
			t.Fatalf("want 2 with ErrNotInstalled, got %d (%v)", code, err)
		}
	})
	t.Run("2 when the file cannot be read", func(t *testing.T) {
		calls := stubLint(t, &lint.Result{}, nil)
		_, _, code, _ := runLintCmd(t, map[string]string{"file": filepath.Join(t.TempDir(), "zmissing.prog.abap")})
		if code != 2 || len(*calls) != 0 {
			t.Fatalf("want 2 and no run, got %d, %d runs", code, len(*calls))
		}
	})
	t.Run("2 for a file name that is not abapGit", func(t *testing.T) {
		calls := stubLint(t, &lint.Result{}, nil)
		bad := writeLintFile(t, "report.txt", "REPORT x.")
		_, _, code, _ := runLintCmd(t, map[string]string{"file": bad})
		if code != 2 || len(*calls) != 0 {
			t.Fatalf("want 2 and no run, got %d, %d runs", code, len(*calls))
		}
	})
	t.Run("2 for a flag error", func(t *testing.T) {
		err := lintCmd.FlagErrorFunc()(lintCmd, errors.New("unknown flag"))
		var status *exitStatusError
		if !errors.As(err, &status) || status.code != 2 {
			t.Fatalf("want status 2, got %v", err)
		}
	})
}

// A rule the program did not run and the include note are shown, not lost.
func TestLintShowsRulesNotRunAndIncludeNote(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zdemo_incl.prog.abap")
	if err := os.WriteFile(path, []byte("WRITE 1."), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "zdemo_incl.prog.xml"), []byte("<PROGDIR><SUBC>I</SUBC></PROGDIR>"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := stubLint(t, &lint.Result{Version: "v", RulesNotRun: []string{"no_such_rule"}}, nil)

	out, errOut, code, _ := runLintCmd(t, map[string]string{"file": path, "rules": "parser_error,no_such_rule"})
	if code != 0 {
		t.Fatalf("want 0, got %d", code)
	}
	if (*calls)[0].Type != lint.Include || strings.Join((*calls)[0].Rules, ",") != "parser_error,no_such_rule" {
		t.Fatalf("program input: %+v", (*calls)[0])
	}
	if !strings.Contains(errOut, "rules not run: no_such_rule") || !strings.Contains(errOut, "without its main program") {
		t.Fatalf("stderr: %q (stdout %q)", errOut, out)
	}

	jsonOut, _, _, _ := runLintCmd(t, map[string]string{"file": path, "json": "true"})
	if !strings.Contains(jsonOut, `"rules_not_run"`) || !strings.Contains(jsonOut, `"note"`) {
		t.Fatalf("json: %s", jsonOut)
	}
}

// --rfc with a class is refused before any read or logon.
func TestLintRFCRefusesClassBeforeAnyCall(t *testing.T) {
	stubLintRFC(t)
	calls := stubLint(t, &lint.Result{}, nil)
	_, _, code, err := runLintCmd(t, map[string]string{"rfc": "true"}, "CLAS", "ZCL_DEMO")
	if code != 2 || err == nil || !strings.Contains(err.Error(), "only in parts") {
		t.Fatalf("want a refusal with status 2, got %d (%v)", code, err)
	}
	if len(*calls) != 0 {
		t.Fatal("the program ran")
	}
}

// An object is read once over ADT with GET only, and a read error is status
// 2, never "no findings".
func TestLintReadsObjectOnceOverADT(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	fail := false
	sap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		failing := fail
		mu.Unlock()
		w.Header().Set("X-CSRF-Token", "t")
		if !failing && r.URL.Path == "/sap/bc/adt/programs/programs/ZDEMO_LINT/source/main" {
			_, _ = w.Write([]byte("REPORT zdemo_lint."))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(sap.Close)
	t.Setenv("SAP_URL", sap.URL)
	t.Setenv("SAP_USER", "TESTUSER")
	t.Setenv("SAP_PASSWORD", "secret")
	oldSystemName := systemName
	systemName = ""
	t.Cleanup(func() { systemName = oldSystemName })
	stubLintRFC(t)

	calls := stubLint(t, &lint.Result{Version: "v"}, nil)
	_, _, code, err := runLintCmd(t, nil, "prog", "zdemo_lint")
	if code != 0 || err != nil {
		t.Fatalf("want 0, got %d (%v)", code, err)
	}
	if len(*calls) != 1 || (*calls)[0].Source != "REPORT zdemo_lint." || (*calls)[0].Name != "ZDEMO_LINT" {
		t.Fatalf("program input: %+v", *calls)
	}
	reads := 0
	mu.Lock()
	seen := append([]string(nil), requests...)
	mu.Unlock()
	for _, r := range seen {
		if !strings.HasPrefix(r, "GET ") {
			t.Fatalf("a request that is not a read: %s", r)
		}
		if strings.HasSuffix(r, "/ZDEMO_LINT/source/main") {
			reads++
		}
	}
	if reads != 1 {
		t.Fatalf("want one source read, got %d: %v", reads, seen)
	}

	mu.Lock()
	fail = true
	mu.Unlock()
	calls = stubLint(t, &lint.Result{Version: "v"}, nil)
	out, _, code, err := runLintCmd(t, nil, "PROG", "ZDEMO_LINT")
	if code != 2 || err == nil || len(*calls) != 0 || strings.Contains(out, "no findings") {
		t.Fatalf("want status 2 without a run, got %d (%v), %d runs, out %q", code, err, len(*calls), out)
	}
}
