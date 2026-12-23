package saprfc

import (
	"context"
	"encoding/json"
	"fmt"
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
	if got != (VerifyResult{Reason: reasonNotStarted}) {
		t.Errorf("got %+v, want reason %q only", got, reasonNotStarted)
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
			if got != (VerifyResult{Reason: reasonNotStarted}) {
				t.Errorf("got %+v, want reason %q only", got, reasonNotStarted)
			}
			checkVerifyCounts(t, n, 0, 0)
		})
	}
}

// logonRejected builds the error rfc.Open returns when LogonAndPing fails:
// ErrLogonRejected wrapping the flattened client.ErrSession text.
func logonRejected(text string) error {
	return fmt.Errorf("%w: %v", rfc.ErrLogonRejected,
		fmt.Errorf("client: cpic session: SAP rejected logon: %s", text))
}

func TestVerifyLoginPasswordRefusalIsCredentials(t *testing.T) {
	for _, text := range []string{
		"Name or password is incorrect (repeat logon)", // message 00 152
		"Name or password is incorrect",
	} {
		t.Run(text, func(t *testing.T) {
			n := fakeVerify(t, logonRejected(text), "A4H")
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
// transport error before the logon gives unknown.
func TestVerifyLoginOtherDialErrorsAreUnknown(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"German text", logonRejected("Name oder Kennwort ist nicht richtig")},
		{"locked user", logonRejected("User is locked. Please notify the person responsible")},
		{"text with another suffix", logonRejected("Name or password is incorrect (user locked)")},
		{"lower case", logonRejected("name or password is incorrect")},
		{"no text", fmt.Errorf("%w: client: cpic session: SAP rejected the initial CPIC logon", rfc.ErrLogonRejected)},
		{"text without ErrLogonRejected", fmt.Errorf("client: cpic session: SAP rejected logon: Name or password is incorrect")},
		{"context during logon", fmt.Errorf("%w: %v", rfc.ErrLogonRejected, context.DeadlineExceeded)},
		{"bare context error", context.DeadlineExceeded},
		{"canceled", context.Canceled},
		{"pool timeout", fmt.Errorf("%w: acquire", rfc.ErrPoolExhausted)},
		{"protocol", fmt.Errorf("%w: Host and User are required", rfc.ErrProtocol)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := fakeVerify(t, tc.err, "A4H")
			got := VerifyLogin(context.Background(), verifyParams())
			if got != (VerifyResult{Reason: reasonUnknown}) {
				t.Errorf("got %+v, want reason %q only", got, reasonUnknown)
			}
			checkVerifyCounts(t, n, 1, 0)
		})
	}
}

// After a successful logon, every RFC_SYSTEM_INFO failure gives unknown, never
// not_started, even a transport error: the credentials were already sent.
func TestVerifyLoginSystemInfoErrorIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"missing authorization", fmt.Errorf("RFC_SYSTEM_INFO: No RFC authorization for function module RFC_SYSTEM_INFO")},
		{"not authenticated", fmt.Errorf("%w: RFC_SYSTEM_INFO", rfc.ErrNotAuthenticated)},
		{"transport lost", fmt.Errorf("%w: read tcp: connection reset", rfc.ErrTransport)},
		{"timeout", fmt.Errorf("%w: RFC_SYSTEM_INFO", rfc.ErrTimeout)},
		{"context", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := fakeVerify(t, nil, "")
			rfcSystemID = func(context.Context, *rfc.Client) (string, error) {
				n.infos++
				return "", tc.err
			}
			got := VerifyLogin(context.Background(), verifyParams())
			if got != (VerifyResult{Reason: reasonUnknown}) {
				t.Errorf("got %+v, want reason %q only", got, reasonUnknown)
			}
			checkVerifyCounts(t, n, 1, 1)
		})
	}
}

func TestVerifyLoginUnusableSIDIsUnknown(t *testing.T) {
	for _, sid := range []string{"", "   ", "???", " ??? "} {
		t.Run(fmt.Sprintf("%q", sid), func(t *testing.T) {
			n := fakeVerify(t, nil, sid)
			got := VerifyLogin(context.Background(), verifyParams())
			if got != (VerifyResult{Reason: reasonUnknown}) {
				t.Errorf("got %+v, want reason %q only", got, reasonUnknown)
			}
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
	if got != (VerifyResult{Reason: reasonUnknown}) {
		t.Errorf("got %+v, want reason %q only", got, reasonUnknown)
	}
	checkVerifyCounts(t, n, 1, 1)
}
