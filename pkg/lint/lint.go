// Package lint checks one ABAP source text offline with zabaplint-go
// (github.com/oisee/abapiti, MIT): abaplint's core translated to Go, shipped as
// a prebuilt program. The program is installed next to the running executable,
// pinned by sha256, and nothing is downloaded at run time.
//
// Function module source is not accepted: in a trial with v0.5.2 the program
// ran the statement rules on it but reported nothing from check_syntax,
// unknown_types and unused_variables, while still listing them as run.
package lint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

// EnvProgram names the environment variable with the full path of the program.
const EnvProgram = "VSP_ABAPLINT"

// DefaultABAPVersion is the newest on-premise version in the program's list.
// An older one reports newer statements as parser errors.
const DefaultABAPVersion = "v816"

const (
	defaultTimeout = 30 * time.Second
	maxStdout      = 4 << 20
	maxStderr      = 256 << 10
	maxNameLength  = 40
)

var (
	// ErrNotInstalled means the program is not where it is looked for.
	ErrNotInstalled = errors.New("lint: zabaplint-go is not installed")
	// ErrHashMismatch means the program is not the pinned release asset.
	ErrHashMismatch = errors.New("lint: zabaplint-go does not match the pinned sha256")
)

// ObjectType is the kind of object a source text belongs to.
type ObjectType string

// The supported object types.
const (
	Program   ObjectType = "PROG"
	Include   ObjectType = "INCL"
	Class     ObjectType = "CLAS"
	Interface ObjectType = "INTF"
)

// Input is one source text to check.
type Input struct {
	Type   ObjectType
	Name   string // may carry a namespace: /DEMO/CL_X
	Source string
	// ABAPVersion is DefaultABAPVersion when empty.
	ABAPVersion string
	// Rules replaces the default rules when not empty.
	Rules []string
}

// Finding is one message of one rule. Lines and columns start at 1.
type Finding struct {
	Rule      string
	Severity  string
	Line      int
	Column    int
	EndLine   int
	EndColumn int
	Message   string
}

// Result is the outcome of one run. RulesNotRun lists configured rules the
// program did not execute, for example a name it does not know.
type Result struct {
	Version     string
	Findings    []Finding
	RulesRan    []string
	RulesNotRun []string
}

var (
	// The program accepts any version string and silently ignores one it
	// does not know, so the version is checked here.
	abapVersions = []string{
		"v700", "v702", "v740sp02", "v740sp05", "v740sp08", "v750", "v751", "v752",
		"v753", "v754", "v755", "v756", "v757", "v758", "v816", "Cloud",
	}

	defaultRules = []string{
		"parser_error", "check_syntax", "unknown_types", "db_operation_in_loop",
		"select_performance", "obsolete_statement", "empty_statement",
		"unused_variables", "no_mandt_in_database_operations", "unsecure_fae",
	}
	// An include is checked without its main program, so these three would
	// report names that are declared or used elsewhere.
	notForIncludes = []string{"check_syntax", "unknown_types", "unused_variables"}

	objectName = regexp.MustCompile(`^(/[A-Za-z0-9_]+/)?[A-Za-z0-9_]+$`)
	ruleName   = regexp.MustCompile(`^[a-z0-9_]+$`)
	// Windows device names, which some versions honour even with an extension.
	deviceName = regexp.MustCompile(`^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)
)

type runner struct {
	pin       string
	timeout   time.Duration
	maxStdout int
}

// Lint runs the pinned program on one source text.
func Lint(ctx context.Context, in Input) (*Result, error) {
	platform := runtime.GOOS + "/" + runtime.GOARCH
	pin, ok := pins[platform]
	if !ok {
		return nil, fmt.Errorf("lint: zabaplint-go %s has no build for %s", Version, platform)
	}
	r := runner{pin: pin, timeout: defaultTimeout, maxStdout: maxStdout}
	return r.lint(ctx, in)
}

func (r runner) lint(ctx context.Context, in Input) (*Result, error) {
	if strings.TrimSpace(strings.TrimPrefix(in.Source, "\ufeff")) == "" {
		return nil, errors.New("lint: the source is empty")
	}
	file, err := fileName(in.Type, in.Name)
	if err != nil {
		return nil, err
	}
	rules, err := selectRules(in.Type, in.Rules)
	if err != nil {
		return nil, err
	}
	config, err := buildConfig(in.ABAPVersion, rules)
	if err != nil {
		return nil, err
	}
	program, err := locate()
	if err != nil {
		return nil, err
	}
	if err := verifyHash(program, r.pin); err != nil {
		return nil, err
	}

	dir, err := os.MkdirTemp("", "vsp-lint-*") // created with mode 0700
	if err != nil {
		return nil, fmt.Errorf("lint: %w", err)
	}
	defer os.RemoveAll(dir)
	source := filepath.Join(dir, file)
	configFile := filepath.Join(dir, "abaplint.json")
	if err := os.WriteFile(source, []byte(in.Source), 0o600); err != nil {
		return nil, fmt.Errorf("lint: %w", err)
	}
	if err := os.WriteFile(configFile, config, 0o600); err != nil {
		return nil, fmt.Errorf("lint: %w", err)
	}

	stdout, stderr, err := r.run(ctx, program, dir, "-file", source, "-config", configFile, "-metrics")
	if err != nil {
		return nil, err
	}
	return parseResult(stdout, stderr, file, rules)
}

// locate returns the path of the program: EnvProgram when set, otherwise the
// file next to the running executable.
func locate() (string, error) {
	path := os.Getenv(EnvProgram)
	if path == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("lint: %w", err)
		}
		name := "zabaplint-go"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		path = filepath.Join(filepath.Dir(exe), name)
	}
	// A relative path would be resolved from a directory nobody vetted.
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("lint: %s must be a full path, not %q", EnvProgram, path)
	}
	// Windows starts a path without an extension as path+PATHEXT, which would
	// be another file than the one hashed.
	if runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(path), ".exe") {
		return "", fmt.Errorf("lint: %s must name an .exe file, not %q", EnvProgram, path)
	}
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("%w: expected %s, version %s (asset %s from %s); or set %s",
			ErrNotInstalled, path, Version, assetName(runtime.GOOS, runtime.GOARCH), releasePage, EnvProgram)
	case err != nil:
		return "", fmt.Errorf("lint: %w", err)
	case !info.Mode().IsRegular():
		return "", fmt.Errorf("lint: %s is not a file", path)
	}
	return path, nil
}

// fileName builds the abapGit file name of an object. The name is validated so
// that the file cannot leave the directory it is written to.
func fileName(objType ObjectType, name string) (string, error) {
	var kind string
	switch objType {
	case Program, Include:
		kind = "prog"
	case Class:
		kind = "clas"
	case Interface:
		kind = "intf"
	default:
		return "", fmt.Errorf("lint: unsupported object type %q (PROG, INCL, CLAS, INTF)", objType)
	}
	base := strings.ReplaceAll(strings.ToLower(name), "/", "#")
	if len(name) > maxNameLength || !objectName.MatchString(name) || deviceName.MatchString(base) {
		return "", fmt.Errorf("lint: invalid object name %q", name)
	}
	return base + "." + kind + ".abap", nil
}

// selectRules returns the sorted rules to configure for a run.
func selectRules(objType ObjectType, requested []string) ([]string, error) {
	rules := slices.Clone(requested)
	if len(rules) == 0 {
		rules = slices.Clone(defaultRules)
		if objType == Include {
			rules = slices.DeleteFunc(rules, func(rule string) bool { return slices.Contains(notForIncludes, rule) })
		}
	}
	for _, rule := range rules {
		if !ruleName.MatchString(rule) {
			return nil, fmt.Errorf("lint: invalid rule name %q", rule)
		}
	}
	slices.Sort(rules)
	return slices.Compact(rules), nil
}

// buildConfig writes the abaplint configuration. It has no dependencies, so
// nothing is fetched, and only local names count as missing: every other
// object may exist in the SAP system.
func buildConfig(version string, rules []string) ([]byte, error) {
	if version == "" {
		version = DefaultABAPVersion
	}
	if !slices.Contains(abapVersions, version) {
		return nil, fmt.Errorf("lint: unknown ABAP version %q (%s)", version, strings.Join(abapVersions, ", "))
	}
	enabled := make(map[string]bool, len(rules))
	for _, rule := range rules {
		enabled[rule] = true
	}
	return json.Marshal(map[string]any{
		"global": map[string]any{
			"files":                "/**/*.*",
			"useApackDependencies": false,
			"ruleOptionDefaults":   true,
		},
		"dependencies": []any{},
		"syntax": map[string]any{
			"version":        version,
			"errorNamespace": "^(LCL_|LCX_|LTCL_|LTH_|TY_|LIF_)",
		},
		"rules": enabled,
	})
}
