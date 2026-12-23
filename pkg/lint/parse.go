package lint

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Entries of the Stages list that are processing steps and not rules.
var pipelineStages = []string{"lexer", "statements", "structures", "objects", "macros", "globals", "syntax"}

// parseResult reads the output of a run with -metrics. Anything unexpected is
// an error, so that a broken run never looks like clean source.
func parseResult(stdout, stderr, file string, rules []string) (*Result, error) {
	findings, err := parseFindings(stdout, file)
	if err != nil {
		return nil, err
	}
	stages, err := parseStages(stderr)
	if err != nil {
		return nil, err
	}
	res := &Result{Version: Version, Findings: findings}
	for _, rule := range rules {
		if stages[rule] && !slices.Contains(pipelineStages, rule) {
			res.RulesRan = append(res.RulesRan, rule)
		} else {
			res.RulesNotRun = append(res.RulesNotRun, rule)
		}
	}
	return res, nil
}

// parseFindings reads a count line followed by that many lines of the form
// rule|severity|file|row:col|row:col|message.
func parseFindings(stdout, file string) ([]Finding, error) {
	lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n"), "\n")
	count, err := strconv.Atoi(lines[0])
	if err != nil || count != len(lines)-1 {
		return nil, fmt.Errorf("lint: finding count does not match the output: %s", excerpt(stdout))
	}
	findings := make([]Finding, 0, count)
	for _, line := range lines[1:] {
		f, ok := parseFinding(line, file)
		if !ok {
			return nil, fmt.Errorf("lint: unexpected finding line: %s", excerpt(line))
		}
		findings = append(findings, f)
	}
	return findings, nil
}

func parseFinding(line, file string) (Finding, bool) {
	// The message is last and may itself contain the separator.
	parts := strings.SplitN(line, "|", 6)
	if len(parts) != 6 || parts[0] == "" || parts[1] == "" || parts[2] != file {
		return Finding{}, false
	}
	row, col, startOK := parsePosition(parts[3])
	endRow, endCol, endOK := parsePosition(parts[4])
	return Finding{
		Rule: parts[0], Severity: parts[1],
		Line: row, Column: col, EndLine: endRow, EndColumn: endCol,
		Message: parts[5],
	}, startOK && endOK
}

func parsePosition(s string) (row, col int, ok bool) {
	r, c, found := strings.Cut(s, ":")
	row, rowErr := strconv.Atoi(r)
	col, colErr := strconv.Atoi(c)
	return row, col, found && rowErr == nil && colErr == nil
}

// parseStages returns the names in the Stages field of the metrics object.
func parseStages(stderr string) (map[string]bool, error) {
	var metrics struct{ Stages string }
	if err := json.Unmarshal([]byte(stderr), &metrics); err != nil || metrics.Stages == "" {
		return nil, fmt.Errorf("lint: missing metrics in the output: %s", excerpt(stderr))
	}
	stages := map[string]bool{}
	for _, field := range strings.Fields(metrics.Stages) {
		name, _, found := strings.Cut(field, "=")
		if !found {
			return nil, fmt.Errorf("lint: unexpected metrics: %s", excerpt(metrics.Stages))
		}
		stages[name] = true
	}
	return stages, nil
}

// excerpt shortens program output for an error message.
func excerpt(s string) string {
	const limit = 300
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return strconv.Quote(s)
}
