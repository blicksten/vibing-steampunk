package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/oisee/vibing-steampunk/pkg/adt"
)

// droppingFake hands out a CSRF token to every HEAD and drops every other
// request after reading it, without an answer: the ADT call fails while
// awaiting the headers, with an outcome on its error.
func droppingFake(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("X-CSRF-Token", "TOKEN")
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	return srv
}

func outcomeServer(url string) *Server {
	return NewServer(&Config{BaseURL: url, Username: "TESTUSER", Password: "secret", Client: "001", Mode: "hyperfocused"})
}

// requireOutcomeContent checks that result is an error result whose
// structuredContent serializes to the four outcome keys and nothing else.
func requireOutcomeContent(t *testing.T, result *mcp.CallToolResult) {
	t.Helper()
	if result == nil || !result.IsError {
		t.Fatalf("want an error result, got %+v", result)
	}
	if result.StructuredContent == nil {
		t.Fatalf("structuredContent is nil; text: %s", resultText(result))
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "auth,durationMs,operation,stage" {
		t.Fatalf("structuredContent keys = %v, want auth, durationMs, operation, stage: %s", keys, raw)
	}
	if got["auth"] != "unknown" || got["operation"] != "unknown" || got["stage"] != "awaiting_headers" {
		t.Errorf("structuredContent = %s, want auth unknown, operation unknown, stage awaiting_headers", raw)
	}
	if _, ok := got["durationMs"].(float64); !ok {
		t.Errorf("durationMs is not a number: %s", raw)
	}
}

// requireText checks that result has one text content equal to want.
func requireText(t *testing.T, result *mcp.CallToolResult, want string) {
	t.Helper()
	if len(result.Content) != 1 {
		t.Fatalf("content has %d items, want 1", len(result.Content))
	}
	tc, ok := result.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("content[0] is %T", result.Content[0])
	}
	if tc.Text != want {
		t.Errorf("text changed:\n got %q\nwant %q", tc.Text, want)
	}
}

func requireNoOutcome(t *testing.T, result *mcp.CallToolResult) {
	t.Helper()
	if result == nil || !result.IsError {
		t.Fatalf("want an error result, got %+v", result)
	}
	if result.StructuredContent != nil {
		t.Errorf("structuredContent = %+v, want nil; text: %s", result.StructuredContent, resultText(result))
	}
}

// runQueryText is what handleRunQuery said before the outcome was added.
func runQueryText(t *testing.T, url, sql string) string {
	t.Helper()
	_, err := outcomeServer(url).adtClient.RunQuery(context.Background(), sql, adt.ResolveRowLimit(false, 0))
	var oe *adt.OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("the fake gives no outcome: %v", err)
	}
	return fmt.Sprintf("Failed to run query: %v", err)
}

// tableContentsText is what handleGetTableContents said before the outcome was added.
func tableContentsText(t *testing.T, url, table string) string {
	t.Helper()
	_, err := outcomeServer(url).adtClient.GetTableContents(context.Background(), table, adt.ResolveRowLimit(false, 0), "")
	var oe *adt.OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("the fake gives no outcome: %v", err)
	}
	return fmt.Sprintf("Failed to get table contents: %v", err)
}

const outcomeSQL = "SELECT * FROM T000"

func TestSAPQuerySQLCarriesOutcome(t *testing.T) {
	sap := droppingFake(t)
	want := runQueryText(t, sap.URL, outcomeSQL)
	result, err := outcomeServer(sap.URL).handleUniversalTool(t.Context(), newRequest(map[string]any{
		"action": "query", "params": map[string]any{"sql": outcomeSQL}}))
	if err != nil {
		t.Fatal(err)
	}
	requireOutcomeContent(t, result)
	requireText(t, result, want)
}

func TestSAPQueryTableContentsCarriesOutcome(t *testing.T) {
	sap := droppingFake(t)
	want := tableContentsText(t, sap.URL, "T000")
	result, err := outcomeServer(sap.URL).handleUniversalTool(t.Context(), newRequest(map[string]any{
		"action": "query", "target": "TABL_CONTENTS T000"}))
	if err != nil {
		t.Fatal(err)
	}
	requireOutcomeContent(t, result)
	requireText(t, result, want)
}

func TestRunQueryCarriesOutcome(t *testing.T) {
	sap := droppingFake(t)
	want := runQueryText(t, sap.URL, outcomeSQL)
	result, err := outcomeServer(sap.URL).handleRunQuery(t.Context(), newRequest(map[string]any{"sql_query": outcomeSQL}))
	if err != nil {
		t.Fatal(err)
	}
	requireOutcomeContent(t, result)
	requireText(t, result, want)
}

// SAP(action="read", target="TABL_CONTENTS ...") is not the query action.
func TestSAPReadTableContentsHasNoOutcome(t *testing.T) {
	sap := droppingFake(t)
	want := tableContentsText(t, sap.URL, "T000")
	result, err := outcomeServer(sap.URL).handleUniversalTool(t.Context(), newRequest(map[string]any{
		"action": "read", "target": "TABL_CONTENTS T000"}))
	if err != nil {
		t.Fatal(err)
	}
	requireNoOutcome(t, result)
	requireText(t, result, want)
}

func TestGetTableContentsToolHasNoOutcome(t *testing.T) {
	sap := droppingFake(t)
	want := tableContentsText(t, sap.URL, "T000")
	result, err := outcomeServer(sap.URL).handleGetTableContents(t.Context(), newRequest(map[string]any{"table_name": "T000"}))
	if err != nil {
		t.Fatal(err)
	}
	requireNoOutcome(t, result)
	requireText(t, result, want)
}

// A pinned tool other than the query whose preflight fails is refused
// without an outcome.
func TestPinnedNonQueryPreflightFailureHasNoOutcome(t *testing.T) {
	sap, _ := statusFake(t, http.StatusForbidden)
	s := pinnedServer(t, sap.URL, "A4H.001/DEVELOPER")
	raw := s.mcpServer.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call",
		"params":{"name":"SAP","arguments":{"action":"read","target":"PROG ZTEST"}}}`))
	resp, ok := raw.(mcp.JSONRPCResponse)
	if !ok {
		t.Fatalf("got %T", raw)
	}
	result, _ := resp.Result.(*mcp.CallToolResult)
	if result == nil {
		t.Fatalf("got result %T", resp.Result)
	}
	if !strings.Contains(resultText(result), "preflight") {
		t.Fatalf("the call was not stopped by the preflight:\n%s", resultText(result))
	}
	requireNoOutcome(t, result)
}

// pinnedQueryCall sends SAP(action="query") through the registered tool of a
// server pinned to A4H.001/TESTUSER and returns its result.
func pinnedQueryCall(t *testing.T, s *Server) *mcp.CallToolResult {
	t.Helper()
	raw := s.mcpServer.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call",
		"params":{"name":"SAP","arguments":{"action":"query","params":{"sql":"`+outcomeSQL+`"}}}}`))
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

func pinnedOutcomeServer(t *testing.T, url string) *Server {
	t.Helper()
	p, err := adt.ParseIdentityPin("A4H.001/TESTUSER")
	if err != nil {
		t.Fatal(err)
	}
	return NewServer(&Config{BaseURL: url, Username: "TESTUSER", Password: "secret", Client: "001",
		Mode: "hyperfocused", Expect: p, ExpectSource: "--expect"})
}

// requirePreflightOutcome checks that result carries an outcome of a call the
// pin held back: operation not_sent, the given auth, and no stage key.
func requirePreflightOutcome(t *testing.T, result *mcp.CallToolResult, auth string) {
	t.Helper()
	if result == nil || !result.IsError {
		t.Fatalf("want an error result, got %+v", result)
	}
	if result.StructuredContent == nil {
		t.Fatalf("structuredContent is nil; text: %s", resultText(result))
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["stage"]; ok {
		t.Errorf("structuredContent has a stage key: %s", raw)
	}
	if got["operation"] != "not_sent" || got["auth"] != auth {
		t.Errorf("structuredContent = %s, want operation not_sent, auth %s", raw, auth)
	}
	if _, ok := got["durationMs"].(float64); !ok {
		t.Errorf("durationMs is not a number: %s", raw)
	}
}

// A pinned SAP query whose preflight fails without a 401 was not sent, and
// nothing in the call says the logon was refused.
func TestPinnedQueryPreflightFailureCarriesOutcome(t *testing.T) {
	sap, _ := statusFake(t, http.StatusForbidden)
	result := pinnedQueryCall(t, pinnedOutcomeServer(t, sap.URL))
	requirePreflightOutcome(t, result, "unknown")
}

// A 401 to this call's own preflight makes auth refused; the next call, held
// back by the refusal the pin keeps, saw no 401 of its own.
func TestPinnedQueryPreflight401RefusedOnlyInThisCall(t *testing.T) {
	sap, seen := statusFake(t, http.StatusUnauthorized)
	s := pinnedOutcomeServer(t, sap.URL)
	requirePreflightOutcome(t, pinnedQueryCall(t, s), "refused")
	sent := len(seen())

	requirePreflightOutcome(t, pinnedQueryCall(t, s), "unknown")
	if n := len(seen()); n != sent {
		t.Errorf("the second call reached the server: %d requests after %d", n, sent)
	}
}

// The RunQuery tool, held back by the pin, carries the outcome as the SAP
// query does; another tool held back the same way does not.
func TestPinnedRunQueryToolCarriesOutcome(t *testing.T) {
	for _, tool := range []string{"RunQuery", "GetTableContents"} {
		t.Run(tool, func(t *testing.T) {
			sap, _ := statusFake(t, http.StatusForbidden)
			p, err := adt.ParseIdentityPin("A4H.001/TESTUSER")
			if err != nil {
				t.Fatal(err)
			}
			s := NewServer(&Config{BaseURL: sap.URL, Username: "TESTUSER", Password: "secret", Client: "001",
				Mode: "expert", Expect: p, ExpectSource: "--expect"})
			raw := s.mcpServer.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call",
				"params":{"name":"`+tool+`","arguments":{"sql_query":"`+outcomeSQL+`","table_name":"T000"}}}`))
			resp, ok := raw.(mcp.JSONRPCResponse)
			if !ok {
				t.Fatalf("got %T: %+v", raw, raw)
			}
			result, _ := resp.Result.(*mcp.CallToolResult)
			if tool == "GetTableContents" {
				requireNoOutcome(t, result)
				return
			}
			requirePreflightOutcome(t, result, "unknown")
		})
	}
}

// wrapErr attaches the outcome for the query action only.
func TestWrapErrOutcomeOnlyForQuery(t *testing.T) {
	err := error(&adt.OutcomeError{
		Outcome: adt.RequestOutcome{Auth: adt.AuthUnknown, Operation: adt.OperationUnknown, Stage: adt.StageAwaitingHeaders},
		Err:     errors.New("dropped"),
	})
	read := wrapErr("read", err)
	requireNoOutcome(t, read)
	requireText(t, read, "read failed: dropped")

	query := wrapErr("query", err)
	requireOutcomeContent(t, query)
	requireText(t, query, "query failed: dropped")
}

// A non-query route that fails on the same transport carries no outcome.
func TestNonQueryRouteHasNoOutcome(t *testing.T) {
	sap := droppingFake(t)
	result, err := outcomeServer(sap.URL).handleUniversalTool(t.Context(), newRequest(map[string]any{
		"action": "read", "target": "PROG ZTEST"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resultText(result), "GetSource failed") {
		t.Fatalf("the read did not fail on the transport:\n%s", resultText(result))
	}
	requireNoOutcome(t, result)
}

const (
	hygieneSQLTable = "ZHYGIENE_SQL_SENTINEL"
	hygieneCSRF     = "HYGIENE_CSRF_SENTINEL"
	hygieneCookie   = "HYGIENE_COOKIE_NAME"
	hygieneCookieV  = "HYGIENE_COOKIE_VALUE"
)

// hygieneFake is droppingFake with a sentinel CSRF token and session cookie.
// It records every request it reads, so a test can prove the sentinels went
// over the wire before it checks that structuredContent has none of them.
func hygieneFake(t *testing.T) (*httptest.Server, func() string) {
	t.Helper()
	var mu sync.Mutex
	var seen strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		fmt.Fprintf(&seen, "%s %s\n", r.Method, r.URL.String())
		_ = r.Header.Write(&seen)
		seen.Write(body)
		seen.WriteString("\n")
		mu.Unlock()
		if r.Method == http.MethodHead {
			w.Header().Set("X-CSRF-Token", hygieneCSRF)
			http.SetCookie(w, &http.Cookie{Name: hygieneCookie, Value: hygieneCookieV, Path: "/"})
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	return srv, func() string {
		mu.Lock()
		defer mu.Unlock()
		return seen.String()
	}
}

// hygieneSentinels are the strings that must never reach structuredContent:
// the SQL, the URL and host of the server, the header and cookie names and
// values, the user and the password.
func hygieneSentinels(t *testing.T, url string) []string {
	t.Helper()
	hostPort := strings.TrimPrefix(url, "http://")
	host, _, ok := strings.Cut(hostPort, ":")
	if !ok {
		t.Fatalf("no port in %s", url)
	}
	return []string{
		hygieneSQLTable, "SELECT", url, hostPort, host, "http",
		"X-CSRF-Token", hygieneCSRF, "Cookie", hygieneCookie, hygieneCookieV,
		"Authorization", "Basic", base64.StdEncoding.EncodeToString([]byte("TESTUSER:secret")),
		"TESTUSER", "secret",
	}
}

// requireHygienicOutcome checks that result has structuredContent and that its
// JSON contains none of the sentinels, case ignored.
func requireHygienicOutcome(t *testing.T, result *mcp.CallToolResult, sentinels []string) {
	t.Helper()
	if result == nil || result.StructuredContent == nil {
		t.Fatalf("structuredContent is nil; text: %s", resultText(result))
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	low := strings.ToLower(string(raw))
	for _, s := range sentinels {
		if strings.Contains(low, strings.ToLower(s)) {
			t.Errorf("structuredContent contains %q: %s", s, raw)
		}
	}
}

// The serialized structuredContent of every query route carries none of what
// the call sent: SQL, URL, host, headers, cookie or password.
func TestQueryOutcomeIsHygienic(t *testing.T) {
	sql := "SELECT * FROM " + hygieneSQLTable
	routes := []struct {
		name string
		call func(s *Server) (*mcp.CallToolResult, error)
	}{
		{"SAP query sql", func(s *Server) (*mcp.CallToolResult, error) {
			return s.handleUniversalTool(t.Context(), newRequest(map[string]any{
				"action": "query", "params": map[string]any{"sql": sql}}))
		}},
		{"SAP query TABL_CONTENTS", func(s *Server) (*mcp.CallToolResult, error) {
			return s.handleUniversalTool(t.Context(), newRequest(map[string]any{
				"action": "query", "target": "TABL_CONTENTS " + hygieneSQLTable}))
		}},
		{"RunQuery", func(s *Server) (*mcp.CallToolResult, error) {
			return s.handleRunQuery(t.Context(), newRequest(map[string]any{"sql_query": sql}))
		}},
	}
	for _, rt := range routes {
		t.Run(rt.name, func(t *testing.T) {
			sap, seen := hygieneFake(t)
			result, err := rt.call(outcomeServer(sap.URL))
			if err != nil {
				t.Fatal(err)
			}
			// Positive control: the sentinels were on the wire in this call.
			wire := seen()
			for _, s := range []string{hygieneSQLTable, hygieneCSRF, hygieneCookieV, "Authorization"} {
				if !strings.Contains(wire, s) {
					t.Fatalf("control: %q never went over the wire:\n%s", s, wire)
				}
			}
			requireHygienicOutcome(t, result, hygieneSentinels(t, sap.URL))
		})
	}
}

// queryRoutes are the three query routes the outcome is attached on.
func queryRoutes(t *testing.T, sql string) []struct {
	name string
	call func(s *Server) (*mcp.CallToolResult, error)
} {
	t.Helper()
	return []struct {
		name string
		call func(s *Server) (*mcp.CallToolResult, error)
	}{
		{"SAP query sql", func(s *Server) (*mcp.CallToolResult, error) {
			return s.handleUniversalTool(t.Context(), newRequest(map[string]any{
				"action": "query", "params": map[string]any{"sql": sql}}))
		}},
		{"SAP query TABL_CONTENTS", func(s *Server) (*mcp.CallToolResult, error) {
			return s.handleUniversalTool(t.Context(), newRequest(map[string]any{
				"action": "query", "target": "TABL_CONTENTS T000"}))
		}},
		{"RunQuery", func(s *Server) (*mcp.CallToolResult, error) {
			return s.handleRunQuery(t.Context(), newRequest(map[string]any{"sql_query": sql}))
		}},
	}
}

// A query that is refused before anything is sent, for a missing statement,
// carries no outcome.
func TestQueryValidationErrorHasNoOutcome(t *testing.T) {
	s, sent := blockFreeSQLServer(t, false)
	cases := []struct {
		name string
		call func() (*mcp.CallToolResult, error)
	}{
		{"RunQuery without sql_query", func() (*mcp.CallToolResult, error) {
			return s.handleRunQuery(t.Context(), newRequest(map[string]any{}))
		}},
		{"SAP query without target or sql", func() (*mcp.CallToolResult, error) {
			return s.handleUniversalTool(t.Context(), newRequest(map[string]any{"action": "query"}))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			result, err := c.call()
			if err != nil {
				t.Fatal(err)
			}
			requireNoOutcome(t, result)
		})
	}
	if got := atomic.LoadInt64(sent); got != 0 {
		t.Errorf("%d request(s) reached SAP for a validation error", got)
	}

	// wrapErr for the query action with an error that has no outcome.
	plain := wrapErr("query", errors.New("bad input"))
	requireNoOutcome(t, plain)
	requireText(t, plain, "query failed: bad input")
}

// A query refused by the safety configuration carries no outcome.
func TestQuerySafetyRefusalHasNoOutcome(t *testing.T) {
	cases := []struct {
		name string
		call func(s *Server) (*mcp.CallToolResult, error)
	}{
		{"SAP query sql", func(s *Server) (*mcp.CallToolResult, error) {
			return s.handleUniversalTool(t.Context(), newRequest(map[string]any{
				"action": "query", "params": map[string]any{"sql": outcomeSQL}}))
		}},
		{"SAP query TABL_CONTENTS with sql", func(s *Server) (*mcp.CallToolResult, error) {
			return s.handleUniversalTool(t.Context(), newRequest(map[string]any{
				"action": "query", "target": "TABL_CONTENTS T000", "params": map[string]any{"sql": outcomeSQL}}))
		}},
		{"RunQuery", func(s *Server) (*mcp.CallToolResult, error) {
			return s.handleRunQuery(t.Context(), newRequest(map[string]any{"sql_query": outcomeSQL}))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, sent := blockFreeSQLServer(t, true)
			result, err := c.call(s)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(strings.ToLower(resultText(result)), "safety configuration") {
				t.Fatalf("control: the call was not refused by the safety configuration:\n%s", resultText(result))
			}
			if got := atomic.LoadInt64(sent); got != 0 {
				t.Errorf("%d request(s) reached SAP", got)
			}
			requireNoOutcome(t, result)
		})
	}
}

// answeringFake hands out a CSRF token to every HEAD and answers every other
// request completely with status.
func answeringFake(t *testing.T, status int) (*httptest.Server, *int64) {
	t.Helper()
	var posts int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("X-CSRF-Token", "TOKEN")
			return
		}
		atomic.AddInt64(&posts, 1)
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "nope", status)
	}))
	t.Cleanup(srv.Close)
	return srv, &posts
}

// A query that SAP answers completely with a non-401 status fails with a
// plain *APIError and carries no outcome.
func TestQueryCompleteNon401AnswerHasNoOutcome(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusInternalServerError} {
		for _, rt := range queryRoutes(t, outcomeSQL) {
			t.Run(fmt.Sprintf("%d %s", status, rt.name), func(t *testing.T) {
				sap, posts := answeringFake(t, status)
				// Control: the client error is a plain *APIError without an outcome.
				_, cerr := outcomeServer(sap.URL).adtClient.RunQuery(context.Background(), outcomeSQL, adt.ResolveRowLimit(false, 0))
				var apiErr *adt.APIError
				var oe *adt.OutcomeError
				if !errors.As(cerr, &apiErr) || errors.As(cerr, &oe) {
					t.Fatalf("control: want a plain *APIError, got %T: %v", cerr, cerr)
				}
				atomic.StoreInt64(posts, 0)

				result, err := rt.call(outcomeServer(sap.URL))
				if err != nil {
					t.Fatal(err)
				}
				if atomic.LoadInt64(posts) == 0 {
					t.Fatal("control: the query never reached the fake")
				}
				requireNoOutcome(t, result)
			})
		}
	}
}

// A long call (longCall) that fails with an outcome on its error is left as it was.
func TestLongCallHasNoOutcome(t *testing.T) {
	sap := droppingFake(t)
	result, err := outcomeServer(sap.URL).handleRunUnitTests(t.Context(), newRequest(map[string]any{
		"object_url": "/sap/bc/adt/programs/programs/ztest"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resultText(result), "Unit test run failed") {
		t.Fatalf("the unit test run did not fail on the transport:\n%s", resultText(result))
	}
	requireNoOutcome(t, result)
}
