package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/oisee/open-rfc-go/rfc"
	"github.com/spf13/cobra"

	"github.com/oisee/vibing-steampunk/pkg/lint"
	"github.com/oisee/vibing-steampunk/pkg/saprfc"
)

var lintCmd = &cobra.Command{
	Use:   "lint <TYPE> <NAME> | lint --file <path>",
	Short: "Check one ABAP source offline with the pinned zabaplint-go",
	Long: `Check one ABAP source with zabaplint-go, the pinned program that pkg/lint
runs locally. Only the read of the object goes to SAP; the check itself runs
on this machine. The program must be installed next to vsp (or named by
VSP_ABAPLINT); nothing is downloaded.

  vsp lint <TYPE> <NAME>    reads the object over ADT (--rfc: classic RFC)
  vsp lint --file <path>    checks a local abapGit file; no SAP connection
                            and no logon settings are used

TYPE is PROG, INCL, CLAS or INTF. A file must be named the abapGit way:
<name>.prog.abap, <name>.clas.abap or <name>.intf.abap, with '#' for '/' in
a namespace. A .prog.abap is an include when the .prog.xml next to it says
<SUBC>I</SUBC>. An include is checked without its main program, so
check_syntax, unknown_types and unused_variables are off by default for it.
--rfc cannot read a class: RFC returns a class only in parts.

Exit status: 0 when there are no findings, 1 when there are findings, 2 when
the check could not run (bad arguments, the object or file could not be read,
the program is missing or does not match its pinned sha256).

Examples:
  vsp lint PROG ZDEMO_REPORT
  vsp lint INTF ZIF_DEMO --rfc
  vsp lint --file src/zcl_demo.clas.abap --rules parser_error,obsolete_statement
  vsp lint --file src/zdemo_report.prog.abap --abap-version v750 --json`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runLint,
}

func init() {
	lintCmd.Flags().String("file", "", "Check a local abapGit source file instead of reading from SAP")
	lintCmd.Flags().StringSlice("rules", nil, "Rules to run instead of the defaults (comma-separated)")
	lintCmd.Flags().String("abap-version", "", "ABAP version for the parser (default "+lint.DefaultABAPVersion+")")
	lintCmd.Flags().Bool("rfc", false, "Read the object over classic RFC instead of ADT")
	lintCmd.Flags().Bool("json", false, "Emit the result as JSON")
	// A flag mistake means the check could not run: status 2, not 1.
	lintCmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return &exitStatusError{code: 2, err: err}
	})
	rootCmd.AddCommand(lintCmd)
}

// lintCLIRun runs the program; replaced in tests.
var lintCLIRun = lint.Lint

// lintCLIReadRFC reads a source over classic RFC; replaced in tests.
var lintCLIReadRFC = func(cmd *cobra.Command, objectType, name string) (string, error) {
	var source string
	err := withRFC(cmd, func(ctx context.Context, c *rfc.Client) error {
		read, err := saprfc.ReadSource(ctx, c, objectType, name, "")
		if err != nil {
			return err
		}
		source = strings.Join(read.Lines, "\n")
		return nil
	})
	return source, err
}

type lintCLIFinding struct {
	Rule      string `json:"rule"`
	Severity  string `json:"severity"`
	Line      int    `json:"line"`
	Column    int    `json:"column"`
	EndLine   int    `json:"end_line"`
	EndColumn int    `json:"end_column"`
	Message   string `json:"message"`
}

type lintCLIAnswer struct {
	Version     string           `json:"version"`
	ObjectType  string           `json:"object_type"`
	Name        string           `json:"name"`
	Findings    []lintCLIFinding `json:"findings"`
	RulesNotRun []string         `json:"rules_not_run,omitempty"`
	Note        string           `json:"note,omitempty"`
}

const lintCLIIncludeNote = "An include is checked without its main program: check_syntax, unknown_types and unused_variables are off by default."

func runLint(cmd *cobra.Command, args []string) error {
	if err := lintCommand(cmd, args); err != nil {
		var status *exitStatusError
		if errors.As(err, &status) {
			return err
		}
		return &exitStatusError{code: 2, err: err}
	}
	return nil
}

func lintCommand(cmd *cobra.Command, args []string) error {
	file, _ := cmd.Flags().GetString("file")
	rules, _ := cmd.Flags().GetStringSlice("rules")
	version, _ := cmd.Flags().GetString("abap-version")
	viaRFC, _ := cmd.Flags().GetBool("rfc")
	asJSON, _ := cmd.Flags().GetBool("json")

	var objectType lint.ObjectType
	var name, source string
	if file != "" {
		if len(args) > 0 {
			return fmt.Errorf("give either <TYPE> <NAME> or --file, not both")
		}
		if viaRFC {
			return fmt.Errorf("--rfc reads from SAP and cannot be combined with --file")
		}
		var err error
		objectType, name, err = lintFileObject(file)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("reading %s failed: %w", file, err)
		}
		source = string(data)
	} else {
		if len(args) != 2 {
			return fmt.Errorf("usage: vsp lint <TYPE> <NAME>, or vsp lint --file <path>")
		}
		objectType = lint.ObjectType(strings.ToUpper(strings.TrimSpace(args[0])))
		name = strings.ToUpper(strings.TrimSpace(args[1]))
		switch objectType {
		case lint.Program, lint.Include, lint.Class, lint.Interface:
		default:
			return fmt.Errorf("type %q is not supported (PROG, INCL, CLAS, INTF)", args[0])
		}
		if name == "" {
			return fmt.Errorf("the object name is empty")
		}
		if viaRFC && objectType == lint.Class {
			return fmt.Errorf("--rfc cannot read a class: RFC returns a class only in parts (one include or method at a time), not as one source; read it over ADT")
		}
		var err error
		if viaRFC {
			source, err = lintCLIReadRFC(cmd, string(objectType), name)
		} else {
			source, err = lintReadADT(string(objectType), name, cmd)
		}
		if err != nil {
			return fmt.Errorf("reading %s %s failed: %w", objectType, name, err)
		}
	}

	res, err := lintCLIRun(context.Background(), lint.Input{
		Type:        objectType,
		Name:        name,
		Source:      source,
		ABAPVersion: strings.TrimSpace(version),
		Rules:       rules,
	})
	if err != nil {
		return err
	}

	answer := lintCLIAnswer{
		Version:     res.Version,
		ObjectType:  string(objectType),
		Name:        name,
		Findings:    make([]lintCLIFinding, 0, len(res.Findings)),
		RulesNotRun: res.RulesNotRun,
	}
	for _, f := range res.Findings {
		answer.Findings = append(answer.Findings, lintCLIFinding{
			Rule: f.Rule, Severity: f.Severity, Line: f.Line, Column: f.Column,
			EndLine: f.EndLine, EndColumn: f.EndColumn, Message: f.Message,
		})
	}
	if objectType == lint.Include {
		answer.Note = lintCLIIncludeNote
	}

	out := cmd.OutOrStdout()
	if asJSON {
		data, err := json.MarshalIndent(answer, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(out, string(data))
	} else {
		printLintAnswer(out, cmd.ErrOrStderr(), answer)
	}
	if len(answer.Findings) > 0 {
		return &exitStatusError{code: 1}
	}
	return nil
}

// lintReadADT reads the object over ADT, the only place the command needs
// the system's settings.
func lintReadADT(objectType, name string, cmd *cobra.Command) (string, error) {
	params, err := resolveSystemParams(cmd)
	if err != nil {
		return "", err
	}
	client, err := getClient(params)
	if err != nil {
		return "", err
	}
	return client.GetSource(context.Background(), objectType, name, nil)
}

// lintFileObject takes the object type and name from an abapGit file name.
func lintFileObject(path string) (lint.ObjectType, string, error) {
	parts := strings.Split(strings.ToLower(filepath.Base(path)), ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] != "abap" {
		return "", "", fmt.Errorf("%s is not an abapGit source file name: want <name>.prog.abap, <name>.clas.abap or <name>.intf.abap", filepath.Base(path))
	}
	name := strings.ToUpper(strings.ReplaceAll(parts[0], "#", "/"))
	switch parts[1] {
	case "prog":
		xml := strings.TrimSuffix(path, filepath.Ext(path)) + ".xml"
		if data, err := os.ReadFile(xml); err == nil && strings.Contains(string(data), "<SUBC>I</SUBC>") {
			return lint.Include, name, nil
		}
		return lint.Program, name, nil
	case "clas":
		return lint.Class, name, nil
	case "intf":
		return lint.Interface, name, nil
	}
	return "", "", fmt.Errorf("%s: object kind %q is not supported (prog, clas, intf)", filepath.Base(path), parts[1])
}

// printLintAnswer writes one line per finding, compiler style.
func printLintAnswer(out, errOut io.Writer, answer lintCLIAnswer) {
	if len(answer.Findings) == 0 {
		fmt.Fprintf(out, "OK: no findings in %s %s (zabaplint-go %s)\n", answer.ObjectType, answer.Name, answer.Version)
	}
	for _, f := range answer.Findings {
		fmt.Fprintf(out, "%d:%d: %s: %s: %s\n", f.Line, f.Column, f.Severity, f.Rule, f.Message)
	}
	if len(answer.RulesNotRun) > 0 {
		fmt.Fprintf(errOut, "! rules not run: %s\n", strings.Join(answer.RulesNotRun, ", "))
	}
	if answer.Note != "" {
		fmt.Fprintf(errOut, "! %s\n", answer.Note)
	}
}
