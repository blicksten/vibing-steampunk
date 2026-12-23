package saprfc

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/oisee/open-rfc-go/rfc"
)

// verifyCounts records what one VerifyLogin did against the faked gateway.
type verifyCounts struct {
	dials, dialOK, infos, closes int
	lang                         string // logon language of the last dial
}

// fakeVerify stands in for the gateway: dial fails with dialErr when it is set,
// otherwise succeeds; RFC_SYSTEM_INFO answers sid.
func fakeVerify(t *testing.T, dialErr error, sid string) *verifyCounts {
	t.Helper()
	n := &verifyCounts{}
	oldDial, oldInfo, oldClose := dialRFC, rfcSystemID, closeRFC
	t.Cleanup(func() { dialRFC, rfcSystemID, closeRFC = oldDial, oldInfo, oldClose })
	dialRFC = func(_ context.Context, p Params, _ time.Duration) (*rfc.Client, error) {
		n.dials++
		n.lang = p.Language
		if dialErr != nil {
			return nil, dialErr
		}
		n.dialOK++
		return &rfc.Client{}, nil
	}
	rfcSystemID = func(context.Context, *rfc.Client) (string, error) {
		n.infos++
		return sid, nil
	}
	closeRFC = func(context.Context, *rfc.Client) { n.closes++ }
	return n
}

func verifyParams() Params {
	return Params{Host: "h", Sysnr: "00", Port: 3300, Client: "001", User: "testuser", Password: "pw"}
}

// Every check: at most one dial, a close for each successful dial, and
// RFC_SYSTEM_INFO only after a successful dial, at most once.
func checkVerifyCounts(t *testing.T, n *verifyCounts, wantDials, wantInfos int) {
	t.Helper()
	if n.dials != wantDials || n.infos != wantInfos {
		t.Errorf("dials %d, RFC_SYSTEM_INFO %d; want %d, %d", n.dials, n.infos, wantDials, wantInfos)
	}
	if n.closes != n.dialOK {
		t.Errorf("closes %d, successful dials %d; want equal", n.closes, n.dialOK)
	}
	if n.infos > n.dialOK {
		t.Errorf("RFC_SYSTEM_INFO called %d time(s) after %d successful dial(s)", n.infos, n.dialOK)
	}
}

// checkUnknown checks an unknown result by its log line. A message is given
// exactly when the detail is a class and a three-digit number.
func checkUnknown(t *testing.T, got VerifyResult, line string) {
	t.Helper()
	if got.LogLine() != line {
		t.Errorf("log line = %q, want %q", got.LogLine(), line)
	}
	message := ""
	if m := regexp.MustCompile(`: ([A-Z0-9_/]+ \d{3})(,|$)`).FindStringSubmatch(line); m != nil {
		message = m[1]
	}
	want := VerifyResult{Reason: reasonUnknown, Diagnosis: Diagnosis{got.Diagnosis.Stage, got.Diagnosis.Cause, message}, Detail: got.Detail}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// A missing host, user, client or password gives missing_settings, no dial.
func TestVerifyLoginMissingSettings(t *testing.T) {
	for name, clear := range map[string]func(*Params){
		"host":     func(p *Params) { p.Host = "" },
		"user":     func(p *Params) { p.User = "" },
		"client":   func(p *Params) { p.Client = "" },
		"password": func(p *Params) { p.Password = "" },
	} {
		t.Run(name, func(t *testing.T) {
			n := fakeVerify(t, nil, "A4H")
			p := verifyParams()
			clear(&p)
			if got, want := VerifyLogin(context.Background(), p), NotStarted("precheck", "missing_settings"); got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
			checkVerifyCounts(t, n, 0, 0)
		})
	}
}

func TestVerifyLoginSuccessDialsOnceCallsOnceCloses(t *testing.T) {
	n := fakeVerify(t, nil, " a4h ")
	got := VerifyLogin(context.Background(), verifyParams())
	want := VerifyResult{Verified: true, SystemID: "A4H", Client: "001", User: "TESTUSER"}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	checkVerifyCounts(t, n, 1, 1)
}

func TestVerifyLoginTransportErrorIsNotStarted(t *testing.T) {
	n := fakeVerify(t, fmt.Errorf("rfc: %w: dial tcp: refused", rfc.ErrTransport), "A4H")
	got := VerifyLogin(context.Background(), verifyParams())
	if want := NotStarted("connect", "connect_failed"); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	checkVerifyCounts(t, n, 1, 0)
}

func TestVerifyLoginPinMismatchRefusedBeforeDial(t *testing.T) {
	for _, tc := range []struct{ name, user, client string }{
		{"user", "OTHERUSER", "001"},
		{"client", "TESTUSER", "100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := fakeVerify(t, nil, "A4H")
			p := verifyParams()
			p.User, p.Client = tc.user, tc.client
			p.Expect = pin(t, "A4H.001/TESTUSER")
			got := VerifyLogin(context.Background(), p)
			if want := NotStarted("precheck", "pin_mismatch"); got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
			checkVerifyCounts(t, n, 0, 0)
		})
	}
}

// logonRejected is the error rfc.Open returns when SAP refuses the logon and
// states only a text, as kernel 753 does.
func logonRejected(text string) error { return &rfc.LogonError{Text: text} }

// sapMessage is the same for a reply that states a message class and number.
func sapMessage(class, number, text string) error {
	return &rfc.LogonError{MessageClass: class, MessageType: "E", MessageNumber: number, Text: text}
}

func TestVerifyLoginPasswordRefusalIsCredentials(t *testing.T) {
	for name, err := range map[string]error{
		"text of 00 152":                logonRejected("Name or password is incorrect (repeat logon)"),
		"short text":                    logonRejected("Name or password is incorrect"),
		"text padded with blanks":       logonRejected("Name or password is incorrect (repeat logon)   "),
		"number without text":           sapMessage("00", "152", ""),
		"number with a German text":     sapMessage("00", "152", "Name oder Kennwort ist nicht korrekt"),
		"number, class padded":          sapMessage("00  ", "152", ""),
		"wrapped by an additional text": fmt.Errorf("acquire: %w", sapMessage("00", "152", "")),
	} {
		t.Run(name, func(t *testing.T) {
			n := fakeVerify(t, err, "A4H")
			p := verifyParams()
			p.Language = "D" // VerifyLogin must still log on in English
			got := VerifyLogin(context.Background(), p)
			if got != (VerifyResult{Reason: reasonCredentials}) {
				t.Errorf("got %+v, want reason %q only", got, reasonCredentials)
			}
			if n.lang != "E" {
				t.Errorf("dialled language %q, want E", n.lang)
			}
			checkVerifyCounts(t, n, 1, 0)
		})
	}
}

// Any dial failure other than the exact English password refusal or a
// transport error before the logon gives unknown, and Detail names its cause.
func TestVerifyLoginOtherDialErrorsAreUnknown(t *testing.T) {
	const refusalText = "Name or password is incorrect (repeat logon)"
	for _, tc := range []struct {
		name  string
		err   error
		cause string
	}{
		{"German text", logonRejected("Name oder Kennwort ist nicht richtig"), "sap_message: no number, text of 36 bytes"},
		{"text with another suffix", logonRejected("Name or password is incorrect (user locked)"), "sap_message: no number, text of 43 bytes"},
		{"lower case", logonRejected("name or password is incorrect"), "sap_message: no number, text of 29 bytes"},
		{"no text", &rfc.LogonError{}, "sap_message: no number, text of 0 bytes"},
		{"locked user by number", sapMessage("00", "158", ""), "sap_message: 00 158"},
		{"another number beats the text", sapMessage("00", "158", refusalText), "sap_message: 00 158"},
		{"same number of another class", sapMessage("ZZ", "152", refusalText), "sap_message: ZZ 152"},
		{"class without number", sapMessage("00", "", refusalText), "sap_message: unusual, class of 2 bytes, number of 0 bytes"},
		{"class in a namespace", sapMessage("/DEMO/MSG_1", "001", ""), "sap_message: /DEMO/MSG_1 001"},
		{"class too long", sapMessage(strings.Repeat("A", 21), "001", ""), "sap_message: unusual, class of 21 bytes, number of 3 bytes"},
		{"class with other characters", sapMessage("Name x", "001", ""), "sap_message: unusual, class of 6 bytes, number of 3 bytes"},
		{"class with a line break inside", sapMessage("Z\nZ", "001", ""), "sap_message: unusual, class of 3 bytes, number of 3 bytes"},
		{"number not digits", sapMessage("00", "1x2", ""), "sap_message: unusual, class of 2 bytes, number of 3 bytes"},
		{"not decoded", &rfc.LogonError{UndecodedRule: "error-preamble", UndecodedShape: "0x0103/4 0x0402/88"}, "undecoded_reply: rule error-preamble, fields 0x0103/4 0x0402/88"},
		{"not decoded beats the text", &rfc.LogonError{UndecodedRule: "error-preamble", Text: refusalText}, "undecoded_reply: rule error-preamble, fields "},
		{"refusal text without a type", fmt.Errorf("%w: %s", rfc.ErrLogonRejected, refusalText), "other"},
		{"bare context error", context.DeadlineExceeded, "timeout"},
		{"canceled", context.Canceled, "canceled"},
		{"reset", fmt.Errorf("%w: transport: read: read tcp 127.0.0.1:1: reset", rfc.ErrLogonRejected), "network_error"},
		{"session error", fmt.Errorf("%w: client: cpic session: identity", rfc.ErrLogonRejected), "protocol_error"},
		{"pool timeout", fmt.Errorf("%w: acquire", rfc.ErrPoolExhausted), "other"},
		{"protocol", fmt.Errorf("%w: Host and User are required", rfc.ErrProtocol), "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := fakeVerify(t, tc.err, "A4H")
			got := VerifyLogin(context.Background(), verifyParams())
			checkUnknown(t, got, "stage=logon cause="+tc.cause)
			if raw, err := json.Marshal(got); err != nil || string(raw) != `{"reason":"unknown"}` {
				t.Errorf("answer = %s (%v), want only the reason", raw, err)
			}
			checkVerifyCounts(t, n, 1, 0)
		})
	}
}

// After a successful logon, every RFC_SYSTEM_INFO failure gives unknown, never
// not_started, even a transport error: the credentials were already sent.
func TestVerifyLoginSystemInfoErrorIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		cause string
	}{
		{"missing authorization", &rfc.ABAPException{Kind: rfc.KindRuntime, PlainText: "No RFC authorization for TESTUSER"}, "abap_runtime: no number, text of 33 bytes"},
		{"ABAP message", &rfc.ABAPException{Kind: rfc.KindMessage, MessageClass: "00", MessageNumber: "158"}, "abap_message: 00 158"},
		{"password refusal by number", &rfc.ABAPException{Kind: rfc.KindMessage, MessageClass: "00", MessageNumber: "152"}, "abap_message: 00 152, the password refusal"},
		{"password refusal by text", &rfc.ABAPException{Kind: rfc.KindRuntime, PlainText: "Name or password is incorrect (repeat logon)"}, "abap_runtime: no number, text of 44 bytes, the password refusal"},
		{"second logon refused", sapMessage("00", "152", ""), "sap_message: 00 152"},
		{"not authenticated", fmt.Errorf("%w: RFC_SYSTEM_INFO", rfc.ErrNotAuthenticated), "other"},
		{"transport lost", fmt.Errorf("%w: transport: connection closed", rfc.ErrTransport), "connection_closed"},
		{"timeout", fmt.Errorf("%w: %w", rfc.ErrTimeout, context.DeadlineExceeded), "timeout"},
		{"context", context.Canceled, "canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := fakeVerify(t, nil, "")
			rfcSystemID = func(context.Context, *rfc.Client) (string, error) {
				n.infos++
				return "", tc.err
			}
			got := VerifyLogin(context.Background(), verifyParams())
			checkUnknown(t, got, "stage=system_info cause="+tc.cause)
			checkVerifyCounts(t, n, 1, 1)
		})
	}
}

func TestVerifyLoginUnusableSIDIsUnknown(t *testing.T) {
	for _, sid := range []string{"", "   ", "???", " ??? "} {
		t.Run(fmt.Sprintf("%q", sid), func(t *testing.T) {
			n := fakeVerify(t, nil, sid)
			got := VerifyLogin(context.Background(), verifyParams())
			checkUnknown(t, got, "stage=system_info cause=no_system_id")
			checkVerifyCounts(t, n, 1, 1)
		})
	}
}

// The password never reaches the result or its JSON, even when an error text
// carries it. The client keeps its leading zeros and the dial is in language E.
func TestVerifyLoginNeverLeaksPassword(t *testing.T) {
	const secret = "Zq7-secret-PW-41"
	for _, tc := range []struct {
		name    string
		dialErr error
		infoErr error
	}{
		{"success", nil, nil},
		{"credentials", logonRejected("Name or password is incorrect"), nil},
		{"dial error with password", logonRejected("bad logon " + secret), nil},
		{"transport error with password", fmt.Errorf("%w: %s", rfc.ErrTransport, secret), nil},
		{"system info error with password", nil, fmt.Errorf("RFC_SYSTEM_INFO: %s", secret)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := fakeVerify(t, tc.dialErr, "A4H")
			if tc.infoErr != nil {
				rfcSystemID = func(context.Context, *rfc.Client) (string, error) {
					n.infos++
					return "", tc.infoErr
				}
			}
			p := verifyParams()
			p.Password = secret
			p.Language = "D"
			got := VerifyLogin(context.Background(), p)
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range []string{fmt.Sprintf("%+v", got), fmt.Sprintf("%#v", got), string(raw)} {
				if strings.Contains(s, secret) {
					t.Errorf("password found in %s", s)
				}
			}
			if n.lang != "E" {
				t.Errorf("dialled language %q, want E", n.lang)
			}
			if got.Verified && got.Client != "001" {
				t.Errorf("client %q, want 001", got.Client)
			}
		})
	}
}

func TestVerifyLoginPinSIDMismatchAfterLogonIsUnknown(t *testing.T) {
	n := fakeVerify(t, nil, "XYZ")
	p := verifyParams()
	p.Expect = pin(t, "A4H.001/TESTUSER")
	got := VerifyLogin(context.Background(), p)
	checkUnknown(t, got, "stage=system_info cause=system_mismatch")
	checkVerifyCounts(t, n, 1, 1)
}
