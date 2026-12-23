// handlers_lint.go checks one ABAP source offline with the pinned zabaplint-go
// (pkg/lint): a source given by the caller, or one read from SAP over ADT or
// classic RFC. Only the read goes to SAP; the check itself runs locally.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	openrfc "github.com/oisee/open-rfc-go/rfc"

	"github.com/oisee/vibing-steampunk/pkg/lint"
	"github.com/oisee/vibing-steampunk/pkg/saprfc"
)

// lintRun runs the program; replaced in tests.
var lintRun = lint.Lint

// lintReadRFC reads a source over classic RFC; replaced in tests.
var lintReadRFC = func(ctx context.Context, s *Server, objectType, name string) (src string, err error) {
	c, release, err := s.rfcClientFor(ctx, nil)
	if err != nil {
		return "", err
	}
	defer release()
	// A dead shared connection must not poison every later call.
	defer func() {
		if err != nil && (errors.Is(err, openrfc.ErrTransport) || errors.Is(err, openrfc.ErrClosed)) {
			s.dropSharedRFC(ctx)
		}
	}()
	read, err := saprfc.ReadSource(ctx, c, objectType, name, "")
	if err != nil {
		return "", err
	}
	return strings.Join(read.Lines, "\n"), nil
}

const lintIncludeNote = "An include is checked without its main program: check_syntax, unknown_types and unused_variables are off by default."

type lintFinding struct {
	Rule      string `json:"rule"`
	Severity  string `json:"severity"`
	Line      int    `json:"line"`
	Column    int    `json:"column"`
	EndLine   int    `json:"end_line"`
	EndColumn int    `json:"end_column"`
	Message   string `json:"message"`
}

type lintAnswer struct {
	Version     string        `json:"version"`
	ObjectType  string        `json:"object_type"`
	Name        string        `json:"name"`
	Findings    []lintFinding `json:"findings"`
	RulesNotRun []string      `json:"rules_not_run,omitempty"`
	Note        string        `json:"note,omitempty"`
}

func (s *Server) handleLintSource(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args := request.GetArguments()
	objectType := strings.ToUpper(strings.TrimSpace(getStringParam(args, "object_type")))
	name := strings.ToUpper(strings.TrimSpace(getStringParam(args, "name")))
	if objectType == "" || name == "" {
		return newToolResultError("object_type and name are required"), nil
	}
	switch lint.ObjectType(objectType) {
	case lint.Program, lint.Include, lint.Class, lint.Interface:
	default:
		return newToolResultError(fmt.Sprintf("object_type %q is not supported (PROG, INCL, CLAS, INTF)", objectType)), nil
	}
	via := strings.ToLower(strings.TrimSpace(getStringParam(args, "via")))
	switch via {
	case "", "adt", "rfc":
	default:
		return newToolResultError(fmt.Sprintf("via %q is not supported (adt, rfc)", via)), nil
	}
	if via == "rfc" && objectType == string(lint.Class) {
		return newToolResultError("via=rfc cannot read a class: RFC returns a class only in parts (one include or method at a time), not as one source; use via=adt"), nil
	}
	rules, err := lintRules(args["rules"])
	if err != nil {
		return newToolResultError(err.Error()), nil
	}

	source := getStringParam(args, "source")
	if source == "" {
		if via == "rfc" {
			source, err = lintReadRFC(ctx, s, objectType, name)
		} else {
			source, err = s.adtClient.GetSource(ctx, objectType, name, nil)
		}
		if err != nil {
			return newToolResultError(fmt.Sprintf("reading %s %s failed: %v", objectType, name, err)), nil
		}
	}

	res, err := lintRun(ctx, lint.Input{
		Type:        lint.ObjectType(objectType),
		Name:        name,
		Source:      source,
		ABAPVersion: strings.TrimSpace(getStringParam(args, "abap_version")),
		Rules:       rules,
	})
	if err != nil {
		return newToolResultError(err.Error()), nil
	}

	answer := lintAnswer{
		Version:     res.Version,
		ObjectType:  objectType,
		Name:        name,
		Findings:    make([]lintFinding, 0, len(res.Findings)),
		RulesNotRun: res.RulesNotRun,
	}
	for _, f := range res.Findings {
		answer.Findings = append(answer.Findings, lintFinding{
			Rule: f.Rule, Severity: f.Severity, Line: f.Line, Column: f.Column,
			EndLine: f.EndLine, EndColumn: f.EndColumn, Message: f.Message,
		})
	}
	if objectType == string(lint.Include) {
		answer.Note = lintIncludeNote
	}
	output, err := json.MarshalIndent(answer, "", "  ")
	if err != nil {
		return newToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(string(output)), nil
}

// lintRules reads the optional rules list.
func lintRules(v any) ([]string, error) {
	switch raw := v.(type) {
	case nil:
		return nil, nil
	case []string:
		return raw, nil
	case []any:
		rules := make([]string, 0, len(raw))
		for _, item := range raw {
			rule, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("rules must be a list of rule names, got an item of type %T", item)
			}
			rules = append(rules, rule)
		}
		return rules, nil
	}
	return nil, fmt.Errorf(`rules must be a list of rule names, e.g. ["parser_error"], got %T`, v)
}
