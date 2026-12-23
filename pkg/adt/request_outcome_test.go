package adt

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// outcomeTransport is a basic-auth transport on a real net/http client.
func outcomeTransport(baseURL string) *Transport {
	return NewTransport(NewConfig(baseURL, "user", "secret"))
}

// cookieOutcomeTransport logs on with a session cookie, where a 401 means an
// expired session and is still retried once.
func cookieOutcomeTransport(url string) *Transport {
	return NewTransport(NewConfig(url, "", "", WithCookies(map[string]string{"SAP_SESSIONID": "s1"})))
}

// textsBefore are the Error() texts of the basic outcome cases recorded on
// the transport before the outcome wrapper existed, with the server address
// replaced by HOST. The connect text was recorded on Windows; elsewhere only
// the part before the operating system's dial error is compared.
var textsBefore = map[string]string{
	"closed_listener":   `executing request: Get "http://HOST/sap/bc/adt/x?sap-client=001&sap-language=EN": dial tcp HOST: connectex: No connection could be made because the target machine actively refused it.`,
	"post_no_answer":    `executing request: Post "http://HOST/sap/bc/adt/x?sap-client=001&sap-language=EN": context deadline exceeded`,
	"dropped_body":      `reading response body: unexpected EOF`,
	"401_retry_timeout": `executing retry request: Get "http://HOST/sap/bc/adt/x?sap-client=001&sap-language=EN": context deadline exceeded`,
}

// requireTextBefore fails unless err's text, with host replaced by HOST, is
// the text recorded for the case before the outcome wrapper.
func requireTextBefore(t *testing.T, name, host string, err error) {
	t.Helper()
	got := strings.ReplaceAll(err.Error(), host, "HOST")
	want := textsBefore[name]
	if name == "closed_listener" && runtime.GOOS != "windows" {
		prefix := want[:strings.Index(want, "connectex:")]
		if !strings.HasPrefix(got, prefix) {
			t.Errorf("Error() = %q, want prefix %q", got, prefix)
		}
		return
	}
	if got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// requestCounter counts the requests a test server sees by method and path.
type requestCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func countRequests(h http.Handler) (*requestCounter, http.Handler) {
	rc := &requestCounter{counts: map[string]int{}}
	return rc, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc.mu.Lock()
		rc.counts[r.Method+" "+r.URL.Path]++
		rc.mu.Unlock()
		h.ServeHTTP(w, r)
	})
}

// require fails unless the server saw exactly the requests in want.
func (rc *requestCounter) require(t *testing.T, want map[string]int) {
	t.Helper()
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if len(rc.counts) != len(want) {
		t.Errorf("server saw %v, want %v", rc.counts, want)
		return
	}
	for k, n := range want {
		if rc.counts[k] != n {
			t.Errorf("server saw %v, want %v", rc.counts, want)
			return
		}
	}
}

func outcomeCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestOutcomeNotOnCompleteNon401Answer(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "nope", code)
		}))
		_, err := outcomeTransport(srv.URL).Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
		srv.Close()
		var oe *OutcomeError
		if errors.As(err, &oe) {
			t.Errorf("%d: outcome attached to a complete answer: %+v", code, oe.Outcome)
		}
		if _, ok := err.(*APIError); !ok {
			t.Errorf("%d: error is %T, want a plain *APIError", code, err)
		}
	}
}

func TestOutcomeAfter401ThenFailureIsRefusedAndReachesAPIError(t *testing.T) {
	var gets atomic.Int32
	rc, h := countRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sap/bc/adt/core/discovery" {
			w.Header().Set("X-CSRF-Token", "tok")
			return
		}
		if gets.Add(1) == 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()

	_, err := cookieOutcomeTransport(srv.URL).Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
	var oe *OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("error %T has no outcome", err)
	}
	if oe.Outcome.Auth != AuthRefused || oe.Outcome.Stage != "" {
		t.Errorf("outcome = %+v, want auth refused and no stage", oe.Outcome)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError {
		t.Errorf("errors.As did not reach the final *APIError: %v", err)
	}
	if err.Error() != oe.Err.Error() {
		t.Errorf("Error() changed")
	}
	rc.require(t, map[string]int{"GET /sap/bc/adt/x": 2, "HEAD /sap/bc/adt/core/discovery": 1})
}

func TestOutcomeNotOnRecoveredCall(t *testing.T) {
	var gets atomic.Int32
	rc, h := countRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sap/bc/adt/core/discovery" {
			w.Header().Set("X-CSRF-Token", "tok")
			return
		}
		if gets.Add(1) == 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp, err := cookieOutcomeTransport(srv.URL).Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
	if err != nil || resp == nil || string(resp.Body) != "ok" {
		t.Fatalf("recovered call: resp=%v err=%v", resp, err)
	}
	rc.require(t, map[string]int{"GET /sap/bc/adt/x": 2, "HEAD /sap/bc/adt/core/discovery": 1})
}

func TestOutcomeOnConnectFailure(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()

	var dials atomic.Int32
	ctx := httptrace.WithClientTrace(outcomeCtx(t), &httptrace.ClientTrace{
		ConnectStart: func(string, string) { dials.Add(1) },
	})
	_, err := outcomeTransport(base).Request(ctx, "/sap/bc/adt/x", nil)
	var oe *OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("error %T has no outcome: %v", err, err)
	}
	if oe.Outcome.Stage != StageConnect || oe.Outcome.Auth != AuthUnknown || oe.Outcome.Operation != OperationNotSent {
		t.Errorf("outcome = %+v, want stage connect, auth unknown, operation not_sent", oe.Outcome)
	}
	if n := dials.Load(); n != 1 {
		t.Errorf("%d dial attempts, want 1", n)
	}
	requireTextBefore(t, "closed_listener", strings.TrimPrefix(base, "http://"), err)
}

// The server reads the whole POST and never answers: the request may have
// been acted on, so the operation is unknown, and the failure came while
// waiting for the headers.
func TestOutcomePOSTWithoutAnswerAwaitsHeaders(t *testing.T) {
	var posts atomic.Int32
	release := make(chan struct{})
	rc, h := countRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("X-CSRF-Token", "tok")
			return
		}
		posts.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := outcomeTransport(srv.URL).Request(ctx, "/sap/bc/adt/x", &RequestOptions{Method: http.MethodPost, Body: []byte("payload")})
	var oe *OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("error %T has no outcome: %v", err, err)
	}
	if oe.Outcome.Stage != StageAwaitingHeaders || oe.Outcome.Operation != OperationUnknown || oe.Outcome.Auth != AuthUnknown {
		t.Errorf("outcome = %+v, want stage awaiting_headers, operation unknown, auth unknown", oe.Outcome)
	}
	if n := posts.Load(); n != 1 {
		t.Errorf("server saw %d POSTs, want exactly 1", n)
	}
	// One token fetch, one POST, nothing else.
	rc.require(t, map[string]int{"HEAD /sap/bc/adt/core/discovery": 1, "POST /sap/bc/adt/x": 1})
	requireTextBefore(t, "post_no_answer", srv.Listener.Addr().String(), err)
}

// A 401, then a retry that times out: the refusal stays on the outcome.
func TestOutcome401ThenRetryTimeoutIsRefused(t *testing.T) {
	var gets atomic.Int32
	release := make(chan struct{})
	rc, h := countRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sap/bc/adt/core/discovery" {
			w.Header().Set("X-CSRF-Token", "tok")
			return
		}
		if gets.Add(1) == 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := cookieOutcomeTransport(srv.URL).Request(ctx, "/sap/bc/adt/x", nil)
	var oe *OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("error %T has no outcome: %v", err, err)
	}
	if oe.Outcome.Auth != AuthRefused || oe.Outcome.Operation != OperationUnknown || oe.Outcome.Stage != StageAwaitingHeaders {
		t.Errorf("outcome = %+v, want auth refused, operation unknown, stage awaiting_headers", oe.Outcome)
	}
	if n := gets.Load(); n != 2 {
		t.Errorf("server saw %d operation GETs, want 2 (the 401 and the retry)", n)
	}
	// The retry chain: the 401, one token refresh, one retry; no second logon.
	rc.require(t, map[string]int{"GET /sap/bc/adt/x": 2, "HEAD /sap/bc/adt/core/discovery": 1})
	requireTextBefore(t, "401_retry_timeout", srv.Listener.Addr().String(), err)
}

func TestOutcomeNotSentWhenCSRFFetchFailsBeforePOST(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()

	_, err := outcomeTransport(base).Request(outcomeCtx(t), "/sap/bc/adt/x", &RequestOptions{Method: http.MethodPost})
	var oe *OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("error %T has no outcome: %v", err, err)
	}
	if oe.Outcome.Operation != OperationNotSent || oe.Outcome.Stage != StageConnect {
		t.Errorf("outcome = %+v, want operation not_sent, stage connect", oe.Outcome)
	}
}

func TestOutcomeUnknownOnceAnAttemptGotAnAnswer(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Every later dial is refused: the CSRF refresh after this 401 fails to connect.
		_ = srv.Listener.Close()
		w.Header().Set("Connection", "close")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()

	_, err := cookieOutcomeTransport(srv.URL).Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
	var oe *OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("error %T has no outcome: %v", err, err)
	}
	if oe.Outcome.Operation != OperationUnknown || oe.Outcome.Auth != AuthRefused || oe.Outcome.Stage != StageConnect {
		t.Errorf("outcome = %+v, want operation unknown, auth refused, stage connect", oe.Outcome)
	}
}

type failingDoer struct{}

func (failingDoer) Do(*http.Request) (*http.Response, error) { return nil, errors.New("doer down") }

func TestOutcomeUnknownWithoutARealNetHTTPTransport(t *testing.T) {
	cfg := NewConfig("http://dev.example.local", "user", "secret")
	for name, client := range map[string]HTTPDoer{
		"round tripper": &http.Client{Transport: failingRoundTripper{err: errors.New("rt down")}},
		"doer":          failingDoer{},
	} {
		_, err := NewTransportWithClient(cfg, client).Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
		var oe *OutcomeError
		if !errors.As(err, &oe) {
			t.Fatalf("%s: error %T has no outcome: %v", name, err, err)
		}
		if oe.Outcome.Operation != OperationUnknown || oe.Outcome.Stage != "" {
			t.Errorf("%s: outcome = %+v, want operation unknown, no stage", name, oe.Outcome)
		}
	}
}

func TestOutcomeOnDroppedBody(t *testing.T) {
	rc, h := countRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nshort")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()

	_, err := outcomeTransport(srv.URL).Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
	var oe *OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("error %T has no outcome: %v", err, err)
	}
	if oe.Outcome.Stage != StageReadingResponse || oe.Outcome.Auth != AuthUnknown || oe.Outcome.Operation != OperationUnknown {
		t.Errorf("outcome = %+v, want stage reading_response, auth unknown, operation unknown", oe.Outcome)
	}
	rc.require(t, map[string]int{"GET /sap/bc/adt/x": 1})
	requireTextBefore(t, "dropped_body", srv.Listener.Addr().String(), err)
}

// A 401 on the CSRF HEAD, or on the GET after a HEAD without a token, refuses
// auth; the POST is never sent.
func TestOutcomeCSRFProbe401IsRefused(t *testing.T) {
	for _, headStatus := range []int{http.StatusUnauthorized, http.StatusBadRequest} {
		var posts atomic.Int32
		rc, h := countRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodHead:
				w.WriteHeader(headStatus)
			case http.MethodGet:
				w.WriteHeader(http.StatusUnauthorized)
			default:
				posts.Add(1)
			}
		}))
		srv := httptest.NewServer(h)
		_, err := outcomeTransport(srv.URL).Request(outcomeCtx(t), "/sap/bc/adt/x", &RequestOptions{Method: http.MethodPost})
		srv.Close()
		// A HEAD 401 ends the fetch; any other HEAD answer falls back to one GET.
		wantReqs := map[string]int{"HEAD /sap/bc/adt/core/discovery": 1}
		if headStatus != http.StatusUnauthorized {
			wantReqs["GET /sap/bc/adt/core/discovery"] = 1
		}
		rc.require(t, wantReqs)
		var oe *OutcomeError
		if !errors.As(err, &oe) {
			t.Fatalf("HEAD %d: error %T has no outcome: %v", headStatus, err, err)
		}
		if oe.Outcome.Auth != AuthRefused || oe.Outcome.Operation != OperationNotSent || oe.Outcome.Stage != "" {
			t.Errorf("HEAD %d: outcome = %+v, want auth refused, operation not_sent, no stage", headStatus, oe.Outcome)
		}
		if n := posts.Load(); n != 0 {
			t.Errorf("HEAD %d: server saw %d POSTs, want 0", headStatus, n)
		}
	}
}

// The 401 is read from the status before the body: a truncated 401 body
// still gives auth refused.
func TestOutcome401WithTruncatedBodyIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 401 Unauthorized\r\nContent-Length: 100\r\n\r\nshort")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer srv.Close()

	_, err := outcomeTransport(srv.URL).Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
	var oe *OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("error %T has no outcome: %v", err, err)
	}
	if oe.Outcome.Auth != AuthRefused || oe.Outcome.Stage != StageReadingResponse || oe.Outcome.Operation != OperationUnknown {
		t.Errorf("outcome = %+v, want auth refused, stage reading_response, operation unknown", oe.Outcome)
	}
}

// A preflight 401 refuses this call's auth; the next call hits the cached
// refusal: not sent, and refused, because the password is.
func TestOutcomePreflight401AndCachedRefusal(t *testing.T) {
	var hits atomic.Int32
	sap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer sap.Close()

	c := NewClient(sap.URL, "TESTUSER", "password", WithClient("001"), WithExpect(mustPin(t, "A4H.001/TESTUSER")))
	want := []RequestOutcome{
		{Auth: AuthRefused, Operation: OperationNotSent},
		{Auth: AuthRefused, Operation: OperationNotSent},
	}
	for i, w := range want {
		_, err := c.transport.Request(outcomeCtx(t), pinReadPath, nil)
		var oe *OutcomeError
		if !errors.As(err, &oe) {
			t.Fatalf("call %d: error %T has no outcome: %v", i, err, err)
		}
		if oe.Outcome.Auth != w.Auth || oe.Outcome.Operation != w.Operation || oe.Outcome.Stage != "" {
			t.Errorf("call %d: outcome = %+v, want auth %s, operation %s, no stage", i, oe.Outcome, w.Auth, w.Operation)
		}
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server saw %d requests, want the one preflight request", n)
	}
	_, _, refused := c.IdentityStatus()
	var oe *OutcomeError
	if refused == nil || errors.As(refused, &oe) {
		t.Errorf("cached refusal = %v, want a refusal without an outcome", refused)
	}
}

// A preflight that cannot connect is not the operation's connect failure: the
// operation was not sent and the outcome has no stage.
func TestOutcomePreflightConnectFailureHasNoStage(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()

	c := NewClient(base, "TESTUSER", "secret", WithClient("001"), WithExpect(mustPin(t, "A4H.001/TESTUSER")))
	_, err := c.transport.Request(outcomeCtx(t), pinReadPath, nil)
	var oe *OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("error %T has no outcome: %v", err, err)
	}
	if oe.Outcome.Auth != AuthUnknown || oe.Outcome.Operation != OperationNotSent || oe.Outcome.Stage != "" {
		t.Errorf("outcome = %+v, want auth unknown, operation not_sent, no stage", oe.Outcome)
	}
}

func TestOutcomeErrorKeepsTextAndUnwraps(t *testing.T) {
	inner := &APIError{StatusCode: 401, Message: "Unauthorized", Path: "/sap/bc/adt/x"}
	err := error(&OutcomeError{
		Outcome: RequestOutcome{Auth: AuthRefused, Operation: OperationUnknown},
		Err:     inner,
	})

	if err.Error() != inner.Error() {
		t.Fatalf("Error() = %q, want %q", err.Error(), inner.Error())
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr != inner {
		t.Fatalf("errors.As did not reach the wrapped *APIError")
	}
	var oe *OutcomeError
	if !errors.As(err, &oe) || oe.Outcome.Auth != AuthRefused {
		t.Fatalf("errors.As did not reach the *OutcomeError")
	}
}

func TestRequestOutcomeJSONKeys(t *testing.T) {
	b, err := json.Marshal(RequestOutcome{
		Auth:       AuthUnknown,
		Operation:  OperationNotSent,
		Stage:      StageConnect,
		DurationMs: 12,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"auth":"unknown","operation":"not_sent","stage":"connect","durationMs":12}`
	if string(b) != want {
		t.Fatalf("JSON = %s, want %s", b, want)
	}

	b, err = json.Marshal(RequestOutcome{Auth: AuthRefused, Operation: OperationNotSent})
	if err != nil {
		t.Fatal(err)
	}
	want = `{"auth":"refused","operation":"not_sent","durationMs":0}`
	if string(b) != want {
		t.Fatalf("JSON without stage = %s, want %s", b, want)
	}
}

// The outcome holds only closed enums and a number: no field can carry a URL,
// SQL, a header, a body, a password, a cookie or a token.
func TestRequestOutcomeFieldsHoldNoFreeText(t *testing.T) {
	want := map[string]reflect.Type{
		"Auth":       reflect.TypeOf(AuthUnknown),
		"Operation":  reflect.TypeOf(OperationUnknown),
		"Stage":      reflect.TypeOf(StageConnect),
		"DurationMs": reflect.TypeOf(int64(0)),
	}
	typ := reflect.TypeOf(RequestOutcome{})
	if typ.NumField() != len(want) {
		t.Fatalf("RequestOutcome has %d fields, want %d", typ.NumField(), len(want))
	}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if want[f.Name] != f.Type {
			t.Errorf("field %s has type %v, want %v", f.Name, f.Type, want[f.Name])
		}
		if f.Type == reflect.TypeOf("") {
			t.Errorf("field %s is a plain string", f.Name)
		}
	}
}

// A failed call full of sensitive values leaves none of them in the JSON of
// its outcome.
func TestRequestOutcomeJSONHoldsNoSentinel(t *testing.T) {
	const (
		pathSentinel   = "sentinelpath"
		querySentinel  = "sentinelquery"
		sqlSentinel    = "SELECT sentinelsql FROM sentineltable"
		headerSentinel = "sentinelheader"
		bodySentinel   = "sentinelbody"
		cookieSentinel = "sentinelcookie"
		tokenSentinel  = "sentineltoken"
		userSentinel   = "sentineluser"
		password       = "hunter2"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.SetCookie(w, &http.Cookie{Name: "SAP_SESSIONID", Value: cookieSentinel})
		w.Header().Set("X-CSRF-Token", tokenSentinel)
		if r.Method == http.MethodHead {
			return
		}
		http.Error(w, bodySentinel, http.StatusUnauthorized)
	}))
	defer srv.Close()

	tr := NewTransport(NewConfig(srv.URL, userSentinel, password))
	_, err := tr.Request(outcomeCtx(t), "/sap/bc/adt/"+pathSentinel, &RequestOptions{
		Method:  http.MethodPost,
		Query:   map[string][]string{"q": {querySentinel}},
		Headers: map[string]string{"X-Sentinel": headerSentinel},
		Body:    []byte(sqlSentinel),
	})
	oe := requireOutcome(t, err, RequestOutcome{Auth: AuthRefused, Operation: OperationUnknown})

	b, jerr := json.Marshal(oe.Outcome)
	if jerr != nil {
		t.Fatal(jerr)
	}
	for _, s := range []string{
		pathSentinel, querySentinel, "sentinelsql", headerSentinel, bodySentinel,
		cookieSentinel, tokenSentinel, userSentinel, password, srv.URL,
	} {
		if strings.Contains(string(b), s) {
			t.Errorf("outcome JSON %s contains %q", b, s)
		}
	}
}

func TestOutcomeValues(t *testing.T) {
	got := []string{
		string(AuthConfirmed), string(AuthRefused), string(AuthUnknown),
		string(OperationNotSent), string(OperationUnknown),
		string(StageConnect), string(StageAwaitingHeaders), string(StageReadingResponse),
	}
	want := []string{
		"confirmed", "refused", "unknown",
		"not_sent", "unknown",
		"connect", "awaiting_headers", "reading_response",
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("value %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// requireOutcome fails unless err carries an outcome with want's auth,
// operation and stage.
func requireOutcome(t *testing.T, err error, want RequestOutcome) *OutcomeError {
	t.Helper()
	var oe *OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("error %T has no outcome: %v", err, err)
	}
	if oe.Outcome.Auth != want.Auth || oe.Outcome.Operation != want.Operation || oe.Outcome.Stage != want.Stage {
		t.Errorf("outcome = %+v, want auth %s, operation %s, stage %q", oe.Outcome, want.Auth, want.Operation, want.Stage)
	}
	return oe
}

// waitOrRelease blocks a handler until the client gives up or the test ends.
func waitOrRelease(r *http.Request, release <-chan struct{}) {
	select {
	case <-r.Context().Done():
	case <-release:
	}
}

// With an identity pin, the preflight got a connection and an answer; the
// operation's own dial then fails. The preflight's events are not the
// operation's, so the operation is not_sent.
func TestOutcomePinnedPreflightEventsNotCounted(t *testing.T) {
	var srv *httptest.Server
	var ops atomic.Int32
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != systemInformationPath {
			ops.Add(1)
			return
		}
		_ = srv.Listener.Close()
		w.Header().Set("Connection", "close")
		w.Header().Set("Content-Type", "application/vnd.sap.adt.core.http.systeminformation.v1+json")
		_, _ = w.Write([]byte(`{"systemID":"A4H","client":"001","userName":"TESTUSER","language":"EN"}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "TESTUSER", "secret", WithClient("001"), WithExpect(mustPin(t, "A4H.001/TESTUSER")))
	_, err := c.transport.Request(outcomeCtx(t), pinReadPath, nil)
	requireOutcome(t, err, RequestOutcome{Auth: AuthUnknown, Operation: OperationNotSent, Stage: StageConnect})
	if n := ops.Load(); n != 0 {
		t.Errorf("server saw %d operation requests, want 0", n)
	}
	if _, verified, _ := c.IdentityStatus(); verified == nil {
		t.Errorf("preflight did not verify the identity")
	}
}

// A preflight that times out, on the system information GET or on the
// data preview POST it falls back to, holds the operation back unsent.
func TestOutcomePreflightTimeouts(t *testing.T) {
	const preview = "/sap/bc/adt/datapreview/freestyle"
	for name, want := range map[string]map[string]int{
		"system information GET": {"GET " + systemInformationPath: 1},
		"fallback POST": {"GET " + systemInformationPath: 1,
			"HEAD /sap/bc/adt/core/discovery": 1, "POST " + preview: 1},
	} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			rc, h := countRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == systemInformationPath && name == "system information GET":
					waitOrRelease(r, release)
				case r.URL.Path == systemInformationPath:
					http.NotFound(w, r)
				case r.URL.Path == "/sap/bc/adt/core/discovery":
					w.Header().Set("X-CSRF-Token", "tok")
				case r.URL.Path == preview:
					_, _ = io.Copy(io.Discard, r.Body)
					waitOrRelease(r, release)
				}
			}))
			srv := httptest.NewServer(h)
			defer srv.Close()
			defer close(release)

			c := NewClient(srv.URL, "TESTUSER", "secret", WithClient("001"), WithExpect(mustPin(t, "A4H.001/TESTUSER")))
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			_, err := c.transport.Request(ctx, pinReadPath, nil)
			requireOutcome(t, err, RequestOutcome{Auth: AuthUnknown, Operation: OperationNotSent})
			rc.require(t, want) // the preflight only, never the operation
		})
	}
}

// Callers waiting on the pin while the preflight runs: one request, and every
// call is refused and not sent.
func TestOutcomeConcurrentWaitersOnThePin(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "TESTUSER", "password", WithClient("001"), WithExpect(mustPin(t, "A4H.001/TESTUSER")))
	const callers = 5
	outcomes := make([]RequestOutcome, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := c.transport.Request(outcomeCtx(t), pinReadPath, nil)
			var oe *OutcomeError
			if errors.As(err, &oe) {
				outcomes[i] = oe.Outcome
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	refused := 0
	for i, o := range outcomes {
		if errs[i] == nil || o.Operation != OperationNotSent || o.Stage != "" {
			t.Errorf("caller %d: outcome = %+v, err = %v; want operation not_sent, no stage", i, o, errs[i])
		}
		if o.Auth == AuthRefused {
			refused++
		}
	}
	if refused != callers {
		t.Errorf("%d callers refused, want all %d", refused, callers)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server saw %d requests, want the one preflight request", n)
	}
}

func TestOutcomePOST401WithTruncatedBodyIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("X-CSRF-Token", "tok")
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 401 Unauthorized\r\nContent-Length: 100\r\n\r\nshort")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer srv.Close()

	_, err := outcomeTransport(srv.URL).Request(outcomeCtx(t), "/sap/bc/adt/x", &RequestOptions{Method: http.MethodPost, Body: []byte("payload")})
	requireOutcome(t, err, RequestOutcome{Auth: AuthRefused, Operation: OperationUnknown, Stage: StageReadingResponse})
}

// A POST answered 403 (CSRF required) was sent: whatever fails after it, the
// operation stays unknown.
func TestOutcomePOSTSentThenRecoveryFails(t *testing.T) {
	cases := []struct {
		name      string
		wantStage Stage
		wantPosts int32
		wantHeads int32
	}{
		{"CSRF refresh cannot connect", StageConnect, 1, 1},
		{"retry cannot connect", StageConnect, 1, 2},
		{"retry times out", StageAwaitingHeaders, 2, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var heads, posts atomic.Int32
			release := make(chan struct{})
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					if heads.Add(1) == 2 && tc.name == "retry cannot connect" {
						_ = srv.Listener.Close()
						w.Header().Set("Connection", "close")
					}
					w.Header().Set("X-CSRF-Token", "tok")
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				if posts.Add(1) == 1 {
					if tc.name == "CSRF refresh cannot connect" {
						_ = srv.Listener.Close()
						w.Header().Set("Connection", "close")
					}
					w.Header().Set("X-CSRF-Token", "Required")
					http.Error(w, "CSRF token validation failed", http.StatusForbidden)
					return
				}
				waitOrRelease(r, release)
			}))
			defer srv.Close()
			defer close(release)

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if tc.name == "retry times out" {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 500*time.Millisecond)
			}
			defer cancel()
			_, err := outcomeTransport(srv.URL).Request(ctx, "/sap/bc/adt/x", &RequestOptions{Method: http.MethodPost, Body: []byte("payload")})
			requireOutcome(t, err, RequestOutcome{Auth: AuthUnknown, Operation: OperationUnknown, Stage: tc.wantStage})
			if n := posts.Load(); n != tc.wantPosts {
				t.Errorf("server saw %d POSTs, want %d", n, tc.wantPosts)
			}
			if n := heads.Load(); n != tc.wantHeads {
				t.Errorf("server saw %d token HEADs, want %d", n, tc.wantHeads)
			}
		})
	}
}

func TestOutcome401Then404IsRefusedAndReachesAPIError(t *testing.T) {
	var gets atomic.Int32
	rc, h := countRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sap/bc/adt/core/discovery" {
			w.Header().Set("X-CSRF-Token", "tok")
			return
		}
		if gets.Add(1) == 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.NotFound(w, r)
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()

	_, err := cookieOutcomeTransport(srv.URL).Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
	requireOutcome(t, err, RequestOutcome{Auth: AuthRefused, Operation: OperationUnknown})
	rc.require(t, map[string]int{"GET /sap/bc/adt/x": 2, "HEAD /sap/bc/adt/core/discovery": 1})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		t.Errorf("errors.As did not reach the final 404: %v", err)
	}
}

// A 401, then a CSRF refresh that is refused as well: no transport failure,
// and the call is refused.
func TestOutcome401ThenRefreshRefused(t *testing.T) {
	var gets atomic.Int32
	rc, h := countRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sap/bc/adt/core/discovery" {
			gets.Add(1)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()

	_, err := cookieOutcomeTransport(srv.URL).Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
	requireOutcome(t, err, RequestOutcome{Auth: AuthRefused, Operation: OperationUnknown})
	if n := gets.Load(); n != 1 {
		t.Errorf("server saw %d operation GETs, want 1", n)
	}
	// The refresh HEAD gets a 401 and stops: no GET fallback, no retry.
	rc.require(t, map[string]int{"GET /sap/bc/adt/x": 1, "HEAD /sap/bc/adt/core/discovery": 1})
}

// A name that does not resolve: there is no ConnectDone error to prove the
// request was not sent, so the operation is unknown.
func TestOutcomeDNSFailureIsUnknown(t *testing.T) {
	cfg := NewConfig("http://vsp-outcome-test.invalid", "user", "secret")
	tr := NewTransportWithClient(cfg, &http.Client{Transport: &http.Transport{}})
	_, err := tr.Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) {
		t.Skipf("the resolver did not fail the lookup: %v", err)
	}
	requireOutcome(t, err, RequestOutcome{Auth: AuthUnknown, Operation: OperationUnknown, Stage: StageConnect})
}

// The caller cancels while the server holds the request: the request was
// written, so the operation is unknown.
func TestOutcomeCancelledWhileAwaitingHeaders(t *testing.T) {
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	rc, h := countRequests(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		waitOrRelease(r, release)
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithCancel(outcomeCtx(t))
	go func() {
		<-arrived
		cancel()
	}()
	_, err := outcomeTransport(srv.URL).Request(ctx, "/sap/bc/adt/x", nil)
	requireOutcome(t, err, RequestOutcome{Auth: AuthUnknown, Operation: OperationUnknown, Stage: StageAwaitingHeaders})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error does not unwrap to context.Canceled: %v", err)
	}
	rc.require(t, map[string]int{"GET /sap/bc/adt/x": 1})
}

// Concurrent calls on one transport keep their own records: a 401 on one
// call never reaches another.
func TestOutcomeConcurrentCallsKeepTheirOwnRecords(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sap/bc/adt/core/discovery":
			w.Header().Set("X-CSRF-Token", "tok")
		case "/sap/bc/adt/refused":
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case "/sap/bc/adt/broken":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer srv.Close()

	tr := cookieOutcomeTransport(srv.URL)
	paths := []string{"/sap/bc/adt/refused", "/sap/bc/adt/broken", "/sap/bc/adt/ok"}
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		path := paths[i%len(paths)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := tr.Request(outcomeCtx(t), path, nil)
			var oe *OutcomeError
			switch path {
			case "/sap/bc/adt/refused":
				if !errors.As(err, &oe) || oe.Outcome.Auth != AuthRefused {
					t.Errorf("%s: err = %v, want an outcome with auth refused", path, err)
				}
			case "/sap/bc/adt/broken":
				if errors.As(err, &oe) {
					t.Errorf("%s: outcome %+v leaked into a call without a 401", path, oe.Outcome)
				}
				if _, ok := err.(*APIError); !ok {
					t.Errorf("%s: error is %T, want a plain *APIError", path, err)
				}
			default:
				if err != nil {
					t.Errorf("%s: %v", path, err)
				}
			}
		}()
	}
	wg.Wait()
}

// A call on a reused keep-alive connection that never gets its headers: the
// connection was there, so the operation is unknown.
func TestOutcomeOnReusedConnection(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sap/bc/adt/hang" {
			waitOrRelease(r, release)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	defer close(release)

	tr := outcomeTransport(srv.URL)
	if _, err := tr.Request(outcomeCtx(t), "/sap/bc/adt/ok", nil); err != nil {
		t.Fatalf("first call: %v", err)
	}
	var reused atomic.Bool
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
	})
	_, err := tr.Request(ctx, "/sap/bc/adt/hang", nil)
	requireOutcome(t, err, RequestOutcome{Auth: AuthUnknown, Operation: OperationUnknown, Stage: StageAwaitingHeaders})
	if !reused.Load() {
		t.Errorf("the second call did not reuse the connection")
	}
}

// A stateless request while a stateful one is in flight goes through the
// isolated client; its dial failure is still proven not sent.
func TestOutcomeOnIsolatedClient(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()

	tr := outcomeTransport(base)
	tr.contextInFlight.Add(1)
	defer tr.contextInFlight.Add(-1)
	_, err := tr.Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
	requireOutcome(t, err, RequestOutcome{Auth: AuthUnknown, Operation: OperationNotSent, Stage: StageConnect})
}

// A StdioTransport is not a net/http transport: its failures prove nothing
// about the wire, so the operation is unknown.
func TestOutcomeUnknownOnStdioTransport(t *testing.T) {
	cfg := NewConfig("http://dev.example.local", "user", "secret")
	client := &http.Client{Transport: NewStdioTransport([]string{"vsp-outcome-test-no-such-helper"})}
	_, err := NewTransportWithClient(cfg, client).Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
	var oe *OutcomeError
	if !errors.As(err, &oe) {
		t.Fatalf("error %T has no outcome: %v", err, err)
	}
	if oe.Outcome.Operation != OperationUnknown || oe.Outcome.Auth != AuthUnknown || oe.Outcome.Stage != "" {
		t.Errorf("outcome = %+v, want operation unknown, auth unknown, no stage", oe.Outcome)
	}
}

// A cache hit sends nothing and returns no error, so it carries no outcome,
// and a *Response has no field that could mark it auth confirmed. A miss after
// the hit that fails is still never confirmed.
func TestOutcomeNotOnCacheHit(t *testing.T) {
	var gets atomic.Int32
	rc, h := countRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sap/bc/adt/core/discovery" {
			w.Header().Set("X-CSRF-Token", "tok")
			return
		}
		if gets.Add(1) == 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	srv := httptest.NewServer(h)
	tr := NewTransport(NewConfig(srv.URL, "", "", WithCookies(map[string]string{"SAP_SESSIONID": "s1"}), WithCache(time.Minute)))

	if resp, err := tr.Request(outcomeCtx(t), "/sap/bc/adt/x", nil); err != nil || string(resp.Body) != "ok" {
		t.Fatalf("first call: resp=%v err=%v", resp, err)
	}
	rc.require(t, map[string]int{"GET /sap/bc/adt/x": 2, "HEAD /sap/bc/adt/core/discovery": 1})
	srv.Close()

	resp, err := tr.Request(outcomeCtx(t), "/sap/bc/adt/x", nil)
	if err != nil || resp == nil || string(resp.Body) != "ok" {
		t.Fatalf("cache hit: resp=%v err=%v", resp, err)
	}
	if st := tr.cache.stats(); st.Hits != 1 {
		t.Errorf("cache hits = %d, want 1", st.Hits)
	}
	rc.require(t, map[string]int{"GET /sap/bc/adt/x": 2, "HEAD /sap/bc/adt/core/discovery": 1})

	outcomeTypes := map[reflect.Type]bool{
		reflect.TypeOf(AuthConfirmed):     true,
		reflect.TypeOf(RequestOutcome{}):  true,
		reflect.TypeOf(&RequestOutcome{}): true,
		reflect.TypeOf(&OutcomeError{}):   true,
	}
	rt := reflect.TypeOf(Response{})
	for i := 0; i < rt.NumField(); i++ {
		if f := rt.Field(i); outcomeTypes[f.Type] {
			t.Errorf("Response.%s can carry an outcome", f.Name)
		}
	}

	// A kept-alive connection to the closed server would be tried first, and
	// then the request counts as possibly sent.
	tr.httpClient.(*http.Client).CloseIdleConnections()
	_, err = tr.Request(outcomeCtx(t), "/sap/bc/adt/y", nil)
	requireOutcome(t, err, RequestOutcome{Auth: AuthUnknown, Operation: OperationNotSent, Stage: StageConnect})
}
