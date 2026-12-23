package saprfc

import (
	"context"
	"errors"
	"fmt"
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

	// Detail says for the log why a refused logon is unknown: SAP's message
	// number, or the rule and field lengths of a reply that did not decode. It
	// holds no text or value of the reply and is not part of the answer.
	Detail string `json:"-"`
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

// SAP refuses a wrong password and an unknown user with the same message,
// 00 152. passwordRefusals are its English texts, for a reply that states no
// message number (kernel 753): the text as SAP ships it, and the short form in
// open-rfc-go's fixture.
const (
	passwordRefusalClass  = "00"
	passwordRefusalNumber = "152"
)

var passwordRefusals = []string{
	"Name or password is incorrect (repeat logon)",
	"Name or password is incorrect",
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
		reason, detail := classifyLogonError(err)
		return VerifyResult{Reason: reason, Detail: detail}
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

// classifyLogonError maps a dial error to a reason, and to a detail when SAP
// answered and the reason is unknown. ErrTransport is raised before any
// credentials are sent. A message number decides alone; the text counts only
// when the reply states no number.
func classifyLogonError(err error) (reason, detail string) {
	if errors.Is(err, rfc.ErrTransport) {
		return reasonNotStarted, ""
	}
	var refusal *rfc.LogonError
	if !errors.As(err, &refusal) {
		return reasonUnknown, ""
	}
	class, number := strings.TrimSpace(refusal.MessageClass), strings.TrimSpace(refusal.MessageNumber)
	text := strings.TrimSpace(refusal.Text)
	switch {
	case refusal.UndecodedRule != "" || refusal.UndecodedShape != "":
		return reasonUnknown, fmt.Sprintf("SAP's reply did not decode (rule %s): %s", refusal.UndecodedRule, refusal.UndecodedShape)
	case class == passwordRefusalClass && number == passwordRefusalNumber:
		return reasonCredentials, ""
	case class != "" || number != "":
		return reasonUnknown, "SAP refused the logon with " + messageID(class, number)
	case slices.Contains(passwordRefusals, text):
		return reasonCredentials, ""
	}
	return reasonUnknown, fmt.Sprintf("SAP refused the logon without a message number; its text of %d bytes is not the password refusal", len(text))
}

// messageID names a SAP message for the log. Fields that do not look like a
// message class (up to 20 of A-Z, 0-9, _ and /) and a three-digit number may
// hold anything, so only their lengths are given.
func messageID(class, number string) string {
	const digits = "0123456789"
	if class != "" && len(class) <= 20 && strings.Trim(class, "ABCDEFGHIJKLMNOPQRSTUVWXYZ_/"+digits) == "" &&
		len(number) == 3 && strings.Trim(number, digits) == "" {
		return "message " + class + " " + number
	}
	return fmt.Sprintf("an unusual message: class of %d bytes, number of %d bytes", len(class), len(number))
}
