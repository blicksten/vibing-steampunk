package adt

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
)

// basicLogon remembers what SAP said to the configured password. The first 401
// is final for the client and every transport that shares its record (see
// ShareLogon), which in the MCP server is the whole process: every failed logon
// counts toward locking the account, so nothing that carries the same password
// is sent after it, not a retry, not a token fetch, not another tool's request.
// Only a restart clears it. A cookie or SSO session never gets here: there a
// 401 means the session expired, and it is renewed.
type basicLogon struct {
	mu      sync.Mutex
	refused *LogonRefusedError

	// upgradeRefused is set by a 401 on a WebSocket upgrade while an object is
	// locked: as long as one is, no other WebSocket gets the password. Asking
	// ADT with no object locked clears it, when ADT accepts the password.
	upgradeRefused atomic.Bool
}

// LogonRefusedError says a request was not sent, because SAP refused the
// configured password earlier in this process.
type LogonRefusedError struct {
	User string
}

func (e *LogonRefusedError) Error() string {
	return "authentication failed (401): SAP refused the password of " + e.User + " earlier in this process; this request was not sent, " +
		"because every failed logon counts toward locking the account. Fix the password and restart vsp"
}

// Unwrap lets a caller that decides on the status see the 401.
func (e *LogonRefusedError) Unwrap() error {
	return &APIError{StatusCode: http.StatusUnauthorized, Message: "Unauthorized"}
}

// refusal is the error for a request that must not be sent, or nil. A nil
// record refuses nothing.
func (b *basicLogon) refusal() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refused == nil {
		return nil
	}
	return b.refused
}

// note records SAP's answer to a request that carried user's password.
func (b *basicLogon) note(user string, status int) {
	if b == nil || status != http.StatusUnauthorized {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refused == nil {
		b.refused = &LogonRefusedError{User: strings.ToUpper(user)}
	}
}

// noteLogon records the answer to req when req carried the password.
func (t *Transport) noteLogon(req *http.Request, resp *http.Response) {
	if resp == nil {
		return
	}
	if user, _, ok := req.BasicAuth(); ok {
		t.basic.note(user, resp.StatusCode)
	}
}

// provePassword asks ADT about the password right before a WebSocket uses it:
// some systems answer 401 to basic auth on the upgrade whatever the password,
// so that 401 alone would not say whether the password is wrong. accepted is
// true when ADT has just let the user in; a 403 is a missing authorization, so
// it counts. false without an error means another answer (404, 500), which
// proves nothing.
//
// While an object is locked nothing is asked, and locked is true: a probe could
// end the session the lock lives in. After a 401 on an upgrade in that state the
// answer is an error until the object is unlocked and ADT can be asked.
func (t *Transport) provePassword(ctx context.Context) (accepted, locked bool, err error) {
	if t.locks != nil && t.locks.present() {
		if err := t.basic.refusal(); err != nil {
			return false, true, err
		}
		if t.basic.upgradeRefused.Load() {
			return false, true, errors.New("an earlier WebSocket upgrade got HTTP 401 while an object was locked, so the password is not sent again; unlock the object and try again")
		}
		return false, true, nil
	}
	// GET as well: older releases answer the HEAD with 400.
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		_, status, _, err := t.probeCSRFToken(ctx, method, false)
		if err != nil {
			return false, false, err
		}
		if err := t.basic.refusal(); err != nil {
			return false, false, err
		}
		if status < http.StatusBadRequest || status == http.StatusForbidden {
			t.basic.upgradeRefused.Store(false)
			return true, false, nil
		}
	}
	return false, false, nil
}

// ShareLogon makes t stop when c's password is refused, and the other way
// round: a second transport of the same process with the same password.
func (t *Transport) ShareLogon(c *Client) {
	if c != nil && c.transport != nil {
		t.basic = c.transport.basic
	}
}

// LogonRefused is a *LogonRefusedError once SAP has refused the configured
// password, and nil before. A caller about to send the same password by
// another road (classic RFC) asks first.
func (c *Client) LogonRefused() error {
	if c == nil || c.transport == nil {
		return nil
	}
	return c.transport.basic.refusal()
}

// NoteLogonRefused stops c as a 401 would: classic RFC has just refused the
// password c is configured with.
func (c *Client) NoteLogonRefused() {
	if c != nil && c.transport != nil && c.config.HasBasicAuth() {
		c.transport.basic.note(c.config.Username, http.StatusUnauthorized)
	}
}
