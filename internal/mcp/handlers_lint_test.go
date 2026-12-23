package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/oisee/vibing-steampunk/pkg/adt"
	"github.com/oisee/vibing-steampunk/pkg/lint"
)

// lintSAP is a fake SAP that records every request and serves one program
// source unless told to fail.
type lintSAP struct {
	mu       sync.Mutex
	requests []string
	fail     bool
}

func newLintSAP(t *testing.T) (*lintSAP, *Server) {
	t.Helper()
	fake := &lintSAP{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.requests = append(fake.requests, r.Method+" "+r.URL.Path)
		failing := fake.fail
		fake.mu.Unlock()
		w.Header().Set("X-CSRF-Token", "t")
		if !failing && strings.EqualFold(r.URL.Path, "/sap/bc/adt/programs/programs/ZDEMO_LINT/source/main") {
			_, _ = w.Write([]byte("REPORT zdemo_lint."))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return fake, &Server{adtClient: adt.NewClient(srv.URL, "TESTUSER", "secret")}
}

func (f *lintSAP) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// stubLintProgram replaces the program for one test and records each input.
func stubLintProgram(t *testing.T, res *lint.Result, err error) *[]lint.Input {
	t.Helper()
	var calls []lint.Input
	old := lintRun
	lintRun = func(_ context.Context, in lint.Input) (*lint.Result, error) {
		calls = append(calls, in)
		return res, err
	}
	t.Cleanup(func() { lintRun = old })
	return &calls
}

// stubLintRFCRead replaces the RFC read; nil source fails the test if reached.
func stubLintRFCRead(t *testing.T, source *string) *int {
	t.Helper()
	reads := 0
	old := lintReadRFC
	lintReadRFC = func(context.Context, *Server, string, string) (string, error) {
		reads++
		if source == nil {
			t.Error("RFC read was reached")
			return "", errors.New("unexpected")
		}
		return *source, nil
	}
	t.Cleanup(func() { lintReadRFC = old })
	return &reads
}

func callLint(t *testing.T, s *Server, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	res, err := s.handleLintSource(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func decodeLintAnswer(t *testing.T, res *mcp.CallToolResult) lintAnswer {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool error: %s", resultText(res))
	}
	var answer lintAnswer
	if err := json.Unmarshal([]byte(resultText(res)), &answer); err != nil {
		t.Fatalf("answer is not JSON: %v\n%s", err, resultText(res))
	}
	return answer
}

// A given source sends nothing to SAP, also through the analyze route.
func TestLintSource_GivenSourceSendsNothing(t *testing.T) {
	fake, s := newLintSAP(t)
	stubLintRFCRead(t, nil)
	finding := lint.Finding{Rule: "obsolete_statement", Severity: "Error", Line: 2, Column: 3, EndLine: 2, EndColumn: 9, Message: "demo"}
	calls := stubLintProgram(t, &lint.Result{Version: "v0.0.0-test", Findings: []lint.Finding{finding}}, nil)

	res, handled, err := s.routeCodeIntelAction(context.Background(), "analyze", "", "", map[string]any{
		"type": "lint", "object_type": "prog", "name": "zdemo_given", "source": "REPORT zdemo_given.",
	})
	if err != nil || !handled {
		t.Fatalf("route: handled=%v err=%v", handled, err)
	}
	answer := decodeLintAnswer(t, res)
	if got := fake.seen(); len(got) != 0 {
		t.Fatalf("requests sent to SAP: %v", got)
	}
	if len(*calls) != 1 || (*calls)[0].Source != "REPORT zdemo_given." || (*calls)[0].Type != lint.Program || (*calls)[0].Name != "ZDEMO_GIVEN" {
		t.Fatalf("program input: %+v", *calls)
	}
	if answer.Version != "v0.0.0-test" || len(answer.Findings) != 1 {
		t.Fatalf("answer: %+v", answer)
	}
	want := lintFinding{Rule: "obsolete_statement", Severity: "Error", Line: 2, Column: 3, EndLine: 2, EndColumn: 9, Message: "demo"}
	if answer.Findings[0] != want {
		t.Fatalf("finding: %+v, want %+v", answer.Findings[0], want)
	}
}

// An object is read exactly once over ADT and nothing is written.
func TestLintSource_ReadsObjectOnceWithoutWriting(t *testing.T) {
	fake, s := newLintSAP(t)
	stubLintRFCRead(t, nil)
	calls := stubLintProgram(t, &lint.Result{Version: "v"}, nil)

	answer := decodeLintAnswer(t, callLint(t, s, map[string]any{"object_type": "PROG", "name": "ZDEMO_LINT"}))
	if len(*calls) != 1 || (*calls)[0].Source != "REPORT zdemo_lint." {
		t.Fatalf("program input: %+v", *calls)
	}
	if answer.Findings == nil || len(answer.Findings) != 0 {
		t.Fatalf("findings: %#v", answer.Findings)
	}
	reads := 0
	for _, r := range fake.seen() {
		if !strings.HasPrefix(r, "GET ") {
			t.Fatalf("a request that is not a read: %s", r)
		}
		if strings.HasSuffix(strings.ToUpper(r), "/ZDEMO_LINT/SOURCE/MAIN") {
			reads++
		}
	}
	if reads != 1 {
		t.Fatalf("want one source read, got %d: %v", reads, fake.seen())
	}
}

// via=rfc reads once over RFC and sends nothing over ADT.
func TestLintSource_ViaRFCReadsOnce(t *testing.T) {
	fake, s := newLintSAP(t)
	src := "INTERFACE zif_demo_lint PUBLIC. ENDINTERFACE."
	reads := stubLintRFCRead(t, &src)
	calls := stubLintProgram(t, &lint.Result{Version: "v"}, nil)

	decodeLintAnswer(t, callLint(t, s, map[string]any{"object_type": "INTF", "name": "ZIF_DEMO_LINT", "via": "rfc"}))
	if *reads != 1 || len(*calls) != 1 || (*calls)[0].Source != src {
		t.Fatalf("reads=%d program input: %+v", *reads, *calls)
	}
	if got := fake.seen(); len(got) != 0 {
		t.Fatalf("ADT requests on an RFC read: %v", got)
	}
}

// A read error is a tool error and never becomes "no findings".
func TestLintSource_ReadErrorIsNotNoFindings(t *testing.T) {
	fake, s := newLintSAP(t)
	fake.fail = true
	stubLintRFCRead(t, nil)
	calls := stubLintProgram(t, &lint.Result{Version: "v"}, nil)

	res := callLint(t, s, map[string]any{"object_type": "PROG", "name": "ZDEMO_LINT"})
	text := resultText(res)
	if !res.IsError || !strings.Contains(text, "reading PROG ZDEMO_LINT failed") {
		t.Fatalf("want a read error, got IsError=%v %q", res.IsError, text)
	}
	if len(*calls) != 0 || strings.Contains(text, `"findings"`) {
		t.Fatalf("the program ran or findings were reported: %d runs, %q", len(*calls), text)
	}
}

// A missing program is a tool error carrying pkg/lint's text.
func TestLintSource_MissingProgramIsVisible(t *testing.T) {
	_, s := newLintSAP(t)
	missing := fmt.Errorf("%w: zabaplint-go not found next to vsp", lint.ErrNotInstalled)
	stubLintProgram(t, nil, missing)

	res := callLint(t, s, map[string]any{"object_type": "PROG", "name": "ZDEMO_X", "source": "REPORT zdemo_x."})
	if !res.IsError || !strings.Contains(resultText(res), lint.ErrNotInstalled.Error()) {
		t.Fatalf("want the not-installed error, got IsError=%v %q", res.IsError, resultText(res))
	}
}

// A rule that did not run is in the answer, and an include carries its note.
func TestLintSource_RulesNotRunAndIncludeNote(t *testing.T) {
	_, s := newLintSAP(t)
	calls := stubLintProgram(t, &lint.Result{Version: "v", RulesNotRun: []string{"no_such_rule"}}, nil)

	answer := decodeLintAnswer(t, callLint(t, s, map[string]any{
		"object_type": "INCL", "name": "ZDEMO_INCL", "source": "WRITE 1.",
		"rules": []any{"parser_error", "no_such_rule"}, "abap_version": "v750",
	}))
	if len(answer.RulesNotRun) != 1 || answer.RulesNotRun[0] != "no_such_rule" {
		t.Fatalf("rules_not_run: %v", answer.RulesNotRun)
	}
	if answer.Note != lintIncludeNote {
		t.Fatalf("note: %q", answer.Note)
	}
	in := (*calls)[0]
	if strings.Join(in.Rules, ",") != "parser_error,no_such_rule" || in.ABAPVersion != "v750" || in.Type != lint.Include {
		t.Fatalf("program input: %+v", in)
	}
}

// via=rfc with a class is refused before any read or program run.
func TestLintSource_RFCRefusesClassBeforeAnyCall(t *testing.T) {
	fake, s := newLintSAP(t)
	reads := stubLintRFCRead(t, nil)
	calls := stubLintProgram(t, &lint.Result{}, nil)

	res := callLint(t, s, map[string]any{"object_type": "CLAS", "name": "ZCL_DEMO_LINT", "via": "rfc"})
	if !res.IsError || !strings.Contains(resultText(res), "only in parts") {
		t.Fatalf("want a refusal, got IsError=%v %q", res.IsError, resultText(res))
	}
	if *reads != 0 || len(*calls) != 0 || len(fake.seen()) != 0 {
		t.Fatalf("a call was made: rfc=%d runs=%d adt=%v", *reads, len(*calls), fake.seen())
	}
}
