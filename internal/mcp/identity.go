package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/oisee/vibing-steampunk/pkg/adt"
	"github.com/oisee/vibing-steampunk/pkg/saprfc"
)

// identityRefusal holds a tool call to the identity pin before it runs.
//
// The ADT client already refuses every request on its own once the pin does
// not match; this is here for the tools that reach SAP by another road
// (WebSocket, classic RFC), which would otherwise log on before anything asked
// who is on the other end. Without a pin it returns nil at once and sends
// nothing. SAP() with no action, "info" and "help" are let through: the card
// reports the pin itself, and help needs no system.
func (s *Server) identityRefusal(ctx context.Context, req mcp.CallToolRequest) *mcp.CallToolResult {
	if s == nil || s.adtClient == nil {
		return nil
	}
	if pin, _, _ := s.adtClient.IdentityStatus(); pin == nil {
		return nil
	}
	rfcAction := false
	queryCall := req.Params.Name == "RunQuery" || req.Params.Name == "rq"
	if req.Params.Name == "SAP" {
		action, _ := req.GetArguments()["action"].(string)
		switch strings.ToLower(strings.TrimSpace(action)) {
		case "", "info", "help":
			return nil
		case "query":
			queryCall = true
		case "rfc":
			// A logon check sends no ADT request: it reads only what the
			// pin already holds, and a stored refusal stops it before dialling.
			if isVerifyLoginCall(action, getObject(req.GetArguments(), "params")) {
				if _, _, refused := s.adtClient.IdentityStatus(); refused != nil {
					cause := "" // an ADT 401 has no cause of its own
					if adt.IsIdentityMismatch(refused) {
						cause = saprfc.CausePinMismatch
					}
					return verifyLoginResult(saprfc.NotStarted(saprfc.StagePrecheck, cause))
				}
				return nil
			}
			rfcAction = true
		}
	}
	if err := s.adtClient.VerifyIdentity(ctx); err != nil {
		if rfcAction && rfcChecksPinItself(err) {
			return nil
		}
		if queryCall {
			return queryErrorResult(err.Error(), err)
		}
		return newToolResultError(err.Error())
	}
	return nil
}

// rfcChecksPinItself says an RFC call may go ahead although the ADT preflight
// failed: the RFC route holds the pin on its own connection (the configured
// user and client before dialling, RFC_SYSTEM_INFO after logon), so a system
// without ADT (SAP_BASIS 7.00, an ICF node that is off) keeps working over
// RFC. Not when ADT found another system, and not when SAP refused the
// password: the same password over RFC would count another failed logon.
func rfcChecksPinItself(err error) bool {
	if adt.IsIdentityMismatch(err) {
		return false
	}
	var apiErr *adt.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized {
		return false
	}
	return true
}

// identityLine is the info card's line about the pin, or "" without one.
func (s *Server) identityLine() string {
	pin, verified, refused := s.adtClient.IdentityStatus()
	if pin == nil {
		return ""
	}
	source := ""
	if s.config != nil && s.config.ExpectSource != "" {
		source = " (" + s.config.ExpectSource + ")"
	}
	switch {
	case refused != nil:
		return fmt.Sprintf("  pinned       %s ✗ %v%s\n", pin, refused, source)
	case verified != nil:
		return fmt.Sprintf("  pinned       %s ✓%s\n", pin, source)
	default:
		return fmt.Sprintf("  pinned       %s, not checked yet — the first request to SAP checks it%s\n", pin, source)
	}
}
