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

	// Detail says for the log why the reason is unknown, "stage=<stage>
	// cause=<cause>" and for some causes ": <message number, return codes, or
	// the protocol header, field tags and lengths of a reply>". It is set for
	// every unknown, never holds an error text, a host, a user or a message
	// text, and is not part of the answer.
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
	if p.Host == "" || p.User == "" || p.Client == "" || !passwordSendable(p.Password.Reveal()) {
		return VerifyResult{Reason: reasonNotStarted}
	}
	if p.Expect != nil {
		if err := p.Expect.CheckConfigured(p.User, p.Client); err != nil {
			return VerifyResult{Reason: reasonNotStarted}
		}
	}
	c, err := dialRFC(ctx, p, 0)
	if err != nil {
		return classifyLogonError(err)
	}
	defer closeRFC(ctx, c)

	sid, err := rfcSystemID(ctx, c)
	if err != nil {
		return unknown(stageSystemInfo, errorCause(err))
	}
	sid = strings.ToUpper(strings.TrimSpace(sid))
	if strings.Trim(sid, "?") == "" { // empty, or "???" when the system does not say
		return unknown(stageSystemInfo, "no_system_id")
	}
	user := strings.ToUpper(p.User)
	if p.Expect != nil {
		id := adt.Identity{SID: sid, Client: p.Client, User: user, Source: "RFC_SYSTEM_INFO"}
		if err := p.Expect.Check(id); err != nil {
			return unknown(stageSystemInfo, "system_mismatch")
		}
	}
	return VerifyResult{Verified: true, SystemID: sid, Client: p.Client, User: user}
}

// passwordSendable says whether open-rfc-go can send the password: 1 to 40
// printable ASCII characters. It refuses any other only after it has connected,
// with an error that looks like a refused logon, so this is checked first.
func passwordSendable(password string) bool {
	if password == "" || len(password) > 40 {
		return false
	}
	for i := 0; i < len(password); i++ {
		if password[i] < 0x20 || password[i] > 0x7e {
			return false
		}
	}
	return true
}

// The stages of a check that can end as unknown: the logon itself, and
// RFC_SYSTEM_INFO after a logon that succeeded.
const (
	stageLogon      = "logon"
	stageSystemInfo = "system_info"
)

func unknown(stage, cause string) VerifyResult {
	return VerifyResult{Reason: reasonUnknown, Detail: "stage=" + stage + " cause=" + cause}
}

// classifyLogonError maps a dial error to a result. ErrTransport is raised
// before any credentials are sent. A message number decides alone; the text
// counts only when the reply states no number.
func classifyLogonError(err error) VerifyResult {
	if errors.Is(err, rfc.ErrTransport) {
		return VerifyResult{Reason: reasonNotStarted}
	}
	var refusal *rfc.LogonError
	if errors.As(err, &refusal) && refusal.UndecodedRule == "" && refusal.UndecodedShape == "" &&
		isPasswordRefusal(refusal.MessageClass, refusal.MessageNumber, refusal.Text) {
		return VerifyResult{Reason: reasonCredentials}
	}
	return unknown(stageLogon, errorCause(err))
}

func isPasswordRefusal(class, number, text string) bool {
	class, number = strings.TrimSpace(class), strings.TrimSpace(number)
	if class != "" || number != "" {
		return class == passwordRefusalClass && number == passwordRefusalNumber
	}
	return slices.Contains(passwordRefusals, strings.TrimSpace(text))
}

// errorCauses names the failures that open-rfc-go reports without a type of
// its own, by the fixed part of its error text. The first match counts.
var errorCauses = []struct{ text, cause string }{
	{"context deadline exceeded", "timeout"},
	{"i/o timeout", "timeout"},
	{"context canceled", "canceled"},
	{"CM_NO_DATA_RECEIVED", "no_data"}, // SAP ended the conversation normally, without a reply
	{"transport: connection closed", "connection_closed"},
	{"transport: ", "network_error"},
	{"appc: ", "protocol_error"},
	{"client: cpic session", "protocol_error"},
}

// errorCause names the cause of err without repeating its text, which may hold
// a host, a user or anything SAP sent.
func errorCause(err error) string {
	var refusal *rfc.LogonError
	if errors.As(err, &refusal) {
		if refusal.UndecodedRule != "" || refusal.UndecodedShape != "" {
			return fmt.Sprintf("undecoded_reply: rule %s, fields %s", refusal.UndecodedRule, refusal.UndecodedShape)
		}
		return "sap_message: " + messageID(refusal.MessageClass, refusal.MessageNumber, refusal.Text)
	}
	var abap *rfc.ABAPException
	if errors.As(err, &abap) {
		text := abap.T100Text
		if text == "" {
			text = abap.PlainText
		}
		cause := "abap_" + string(abap.Kind) + ": " + messageID(abap.MessageClass, abap.MessageNumber, text)
		if isPasswordRefusal(abap.MessageClass, abap.MessageNumber, text) {
			cause += ", the password refusal"
		}
		return cause
	}
	text := err.Error()
	if _, codes, ok := strings.Cut(text, "APPC return code "); ok {
		var appc, sap uint32
		if n, _ := fmt.Sscanf(codes, "%d and SAP return code %d", &appc, &sap); n == 2 {
			return fmt.Sprintf("gateway_error: APPC return code %d, SAP return code %d", appc, sap)
		}
	}
	for _, c := range errorCauses {
		if strings.Contains(text, c.text) {
			return c.cause
		}
	}
	return "other"
}

// messageID names a SAP message for the log. Fields that do not look like a
// message class (up to 20 of A-Z, 0-9, _ and /) and a three-digit number may
// hold anything, so only their lengths are given, as for the text of a message
// without both.
func messageID(class, number, text string) string {
	const digits = "0123456789"
	class, number = strings.TrimSpace(class), strings.TrimSpace(number)
	switch {
	case class == "" && number == "":
		return fmt.Sprintf("no number, text of %d bytes", len(strings.TrimSpace(text)))
	case class != "" && len(class) <= 20 && strings.Trim(class, "ABCDEFGHIJKLMNOPQRSTUVWXYZ_/"+digits) == "" &&
		len(number) == 3 && strings.Trim(number, digits) == "":
		return class + " " + number
	}
	return fmt.Sprintf("unusual, class of %d bytes, number of %d bytes", len(class), len(number))
}
