package saprfc

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/oisee/open-rfc-go/rfc"

	"github.com/oisee/vibing-steampunk/pkg/adt"
)

// VerifyResult is the outcome of one VerifyLogin check. On success Verified is
// true and SystemID, Client and User name the logon; otherwise only Reason is
// set. It never carries the password or any error text.
type VerifyResult struct {
	Verified bool   `json:"verified,omitempty"`
	SystemID string `json:"systemId,omitempty"`
	Client   string `json:"client,omitempty"`
	User     string `json:"user,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

const (
	// reasonNotStarted: no credentials reached SAP (refused before dialling,
	// or the connection failed before the logon).
	reasonNotStarted = "not_started"
	// reasonCredentials: SAP rejected the user/password pair.
	reasonCredentials = "credentials"
	// reasonUnknown: anything else, including any doubt.
	reasonUnknown = "unknown"
)

// passwordRefusals are the full Error() texts of rfc.Open when SAP refuses the
// logon with its English password-refusal text (open-rfc-go v0.2.0:
// rfc/client.go wraps internal/client/session.go's "SAP rejected logon:
// <text>"). The first is message 00 152 as SAP ships it, the second the short
// form in open-rfc-go's fixture. SAP uses the same text for an unknown user.
// Only these exact strings count as a credentials refusal.
var passwordRefusals = []string{
	"rfc: logon rejected: client: cpic session: SAP rejected logon: Name or password is incorrect (repeat logon)",
	"rfc: logon rejected: client: cpic session: SAP rejected logon: Name or password is incorrect",
}

// VerifyLogin logs on once with p on a new client, in language E, reads the
// system ID with RFC_SYSTEM_INFO in that logon, and closes the client on every
// path. It sends no other function call and never retries.
func VerifyLogin(ctx context.Context, p Params) VerifyResult {
	p.Language = "E" // the refusal text is matched in English only
	if p.Host == "" || p.User == "" || p.Client == "" || p.Password == "" {
		return VerifyResult{Reason: reasonNotStarted}
	}
	if p.Expect != nil {
		if err := p.Expect.CheckConfigured(p.User, p.Client); err != nil {
			return VerifyResult{Reason: reasonNotStarted}
		}
	}
	c, err := dialRFC(ctx, p, 0)
	if err != nil {
		return VerifyResult{Reason: classifyLogonError(err)}
	}
	defer closeRFC(ctx, c)

	sid, err := rfcSystemID(ctx, c)
	if err != nil {
		return VerifyResult{Reason: reasonUnknown}
	}
	sid = strings.ToUpper(strings.TrimSpace(sid))
	if strings.Trim(sid, "?") == "" { // empty, or "???" when the system does not say
		return VerifyResult{Reason: reasonUnknown}
	}
	user := strings.ToUpper(p.User)
	if p.Expect != nil {
		id := adt.Identity{SID: sid, Client: p.Client, User: user, Source: "RFC_SYSTEM_INFO"}
		if err := p.Expect.Check(id); err != nil {
			return VerifyResult{Reason: reasonUnknown}
		}
	}
	return VerifyResult{Verified: true, SystemID: sid, Client: p.Client, User: user}
}

// classifyLogonError maps a dial error to a reason. ErrTransport is raised
// before any credentials are sent. ErrLogonRejected covers every logon
// failure, so only the exact password-refusal text gives credentials.
func classifyLogonError(err error) string {
	switch {
	case errors.Is(err, rfc.ErrTransport):
		return reasonNotStarted
	case errors.Is(err, rfc.ErrLogonRejected) && slices.Contains(passwordRefusals, err.Error()):
		return reasonCredentials
	default:
		return reasonUnknown
	}
}
