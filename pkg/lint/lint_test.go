package lint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for zabaplint-go: run.go starts it
// with -file first, and the first line of the source picks the behaviour.
func TestMain(m *testing.M) {
	if len(os.Args) == 6 && os.Args[1] == "-file" {
		fakeProgram(os.Args[2], os.Args[4])
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeProgram(source, config string) {
	text, err := os.ReadFile(source)
	if err != nil {
		os.Exit(3)
	}
	raw, err := os.ReadFile(config)
	if err != nil {
		os.Exit(3)
	}
	var cfg struct{ Rules map[string]bool }
	if json.Unmarshal(raw, &cfg) != nil {
		os.Exit(3)
	}
	stages := "lexer=0 syntax=0"
	for rule := range cfg.Rules {
		if !strings.HasPrefix(rule, "no_such") {
			stages += " " + rule + "=0"
		}
	}
	file := filepath.Base(source)
	line := func(rule, message string) string {
		return rule + "|Error|" + file + "|2:3|4:5|" + message + "\n"
	}
	metrics := fmt.Sprintf("{\"Seconds\":0.1,\"Stages\":%q}\n", stages)

	switch mode, _, _ := strings.Cut(string(text), "\n"); mode {
	case "clean":
		fmt.Print("0\n")
	case "findings":
		fmt.Print("2\n" + line("empty_statement", "Remove empty statement") + line("check_syntax", "a | b || c"))
	case "environment":
		fmt.Print("1\n" + line("environment", strings.Join(os.Environ(), ";")))
	case "mismatch":
		fmt.Print("2\n" + line("empty_statement", "only one"))
	case "malformed":
		fmt.Print("1\nempty_statement|Error|" + file + "|2|4:5|message\n")
	case "otherfile":
		fmt.Print("1\nempty_statement|Error|zother.prog.abap|2:3|4:5|message\n")
	case "silent":
		metrics = ""
	case "nometrics":
		fmt.Print("0\n")
		metrics = ""
	case "exit2":
		fmt.Fprintln(os.Stderr, "usage: --file FILE --config CONFIG")
		os.Exit(2)
	case "sleep":
		// The second line names a file that tells the test the child runs.
		if marker := strings.Split(string(text), "\n")[1]; marker != "" {
			if os.WriteFile(marker, nil, 0o600) != nil {
				os.Exit(3)
			}
		}
		time.Sleep(time.Minute)
	case "flood":
		for {
			fmt.Print(strings.Repeat("x", 1024))
		}
	}
	fmt.Fprint(os.Stderr, metrics)
}

// fake points the lookup at the test binary and pins its hash. The returned
// directory receives the temporary directories and must be empty afterwards.
func fake(t *testing.T) (runner, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	tmp := t.TempDir()
	t.Setenv(EnvProgram, exe)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	return runner{pin: hex.EncodeToString(sum[:]), timeout: defaultTimeout, maxStdout: maxStdout}, tmp
}

func assertEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("temporary directory left behind: %v", entries)
	}
}

func input(mode string) Input {
	return Input{Type: Program, Name: "ZDEMO", Source: mode + "\n"}
}

func TestClean(t *testing.T) {
	r, tmp := fake(t)
	res, err := r.lint(context.Background(), input("clean"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Findings) != 0 || len(res.RulesNotRun) != 0 || len(res.RulesRan) != len(defaultRules) || res.Version != Version {
		t.Errorf("unexpected result: %+v", res)
	}
	assertEmpty(t, tmp)
}

func TestFindings(t *testing.T) {
	r, tmp := fake(t)
	res, err := r.lint(context.Background(), input("findings"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Finding{
		{Rule: "empty_statement", Severity: "Error", Line: 2, Column: 3, EndLine: 4, EndColumn: 5, Message: "Remove empty statement"},
		{Rule: "check_syntax", Severity: "Error", Line: 2, Column: 3, EndLine: 4, EndColumn: 5, Message: "a | b || c"},
	}
	if !slices.Equal(res.Findings, want) {
		t.Errorf("findings = %+v", res.Findings)
	}
	assertEmpty(t, tmp)
}

func TestBrokenRuns(t *testing.T) {
	cases := map[string]string{
		"mismatch":  "count does not match",
		"malformed": "unexpected finding line",
		"otherfile": "unexpected finding line",
		"silent":    "count does not match",
		"nometrics": "missing metrics",
		"exit2":     "usage: --file",
		"flood":     "output limit",
	}
	for mode, want := range cases {
		t.Run(mode, func(t *testing.T) {
			r, tmp := fake(t)
			r.maxStdout = 64 << 10
			res, err := r.lint(context.Background(), input(mode))
			if res != nil || err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("result %+v, error %v, want %q", res, err, want)
			}
			assertEmpty(t, tmp)
		})
	}
}

func TestTimeoutAndCancel(t *testing.T) {
	r, tmp := fake(t)
	// Far below the child's one minute: a call that returns later did not
	// kill it.
	const limit = 10 * time.Second

	r.timeout = 300 * time.Millisecond
	start := time.Now()
	if _, err := r.lint(context.Background(), input("sleep\n")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timeout: %v", err)
	}
	if took := time.Since(start); took > limit {
		t.Errorf("timeout returned after %s", took)
	}
	assertEmpty(t, tmp)

	r.timeout = defaultTimeout
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	marker := filepath.Join(t.TempDir(), "running")
	cancelled := make(chan time.Time, 1)
	go func() {
		for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(marker); err == nil {
				break
			}
		}
		cancelled <- time.Now()
		cancel()
	}()
	if _, err := r.lint(ctx, input("sleep\n"+marker)); !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: %v", err)
	}
	if took := time.Since(<-cancelled); took > limit {
		t.Errorf("cancel returned after %s", took)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the child did not run before the cancel: %v", err)
	}
	assertEmpty(t, tmp)
}

func TestEmptySource(t *testing.T) {
	r, tmp := fake(t)
	for _, source := range []string{"", " \t\r\n\n", "\ufeff\n"} {
		res, err := r.lint(context.Background(), Input{Type: Program, Name: "ZDEMO", Source: source})
		if res != nil || err == nil || !strings.Contains(err.Error(), "empty") {
			t.Errorf("%q: result %+v, error %v", source, res, err)
		}
	}
	assertEmpty(t, tmp)
}

func TestProgramNeedsExeOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	for _, name := range []string{"zabaplint-go", "zabaplint-go.cmd"} {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvProgram, path)
		if _, err := locate(); err == nil || !strings.Contains(err.Error(), ".exe") {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	upper := filepath.Join(t.TempDir(), "DEMO.EXE")
	if err := os.WriteFile(upper, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvProgram, upper)
	if _, err := locate(); err != nil {
		t.Errorf("upper case extension: %v", err)
	}
}

func TestWrongHash(t *testing.T) {
	r, tmp := fake(t)
	r.pin = pins["linux/amd64"]
	if _, err := r.lint(context.Background(), input("clean")); !errors.Is(err, ErrHashMismatch) {
		t.Errorf("error = %v", err)
	}
	assertEmpty(t, tmp)
}

func TestMissingProgram(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.exe")
	// Unset: the file next to the test binary, which does not exist either.
	for _, value := range []string{missing, ""} {
		t.Setenv(EnvProgram, value)
		_, err := Lint(context.Background(), input("clean"))
		if !errors.Is(err, ErrNotInstalled) {
			t.Fatalf("%q: error = %v", value, err)
		}
		for _, want := range []string{"zabaplint-go", Version, releasePage} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not name %q", err, want)
			}
		}
	}
	t.Setenv(EnvProgram, "zabaplint-go")
	if _, err := Lint(context.Background(), input("clean")); err == nil || !strings.Contains(err.Error(), "full path") {
		t.Errorf("relative path: %v", err)
	}
}

func TestRuleNotRun(t *testing.T) {
	r, _ := fake(t)
	in := input("clean")
	in.Rules = []string{"no_such_rule", "empty_statement", "syntax", "empty_statement"}
	res, err := r.lint(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.RulesRan, []string{"empty_statement"}) || !slices.Equal(res.RulesNotRun, []string{"no_such_rule", "syntax"}) {
		t.Errorf("ran %v, not run %v", res.RulesRan, res.RulesNotRun)
	}
}

func TestChildEnvironment(t *testing.T) {
	r, _ := fake(t)
	t.Setenv("SAP_PASSWORD", "example-value")
	t.Setenv("VSP_DEMO_TOKEN", "example-value")
	res, err := r.lint(context.Background(), input("environment"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, kv := range strings.Split(res.Findings[0].Message, ";") {
		name, _, _ := strings.Cut(kv, "=")
		names = append(names, strings.ToUpper(name))
	}
	slices.Sort(names)
	want := []string{"TEMP", "TMP", "TMPDIR"}
	if runtime.GOOS == "windows" {
		want = []string{"SYSTEMROOT", "TEMP", "TMP", "TMPDIR"}
	}
	if !slices.Equal(names, want) {
		t.Errorf("child variables = %q, want %q", names, want)
	}
}

func TestFileName(t *testing.T) {
	good := []struct {
		objType ObjectType
		name    string
		want    string
	}{
		{Program, "ZDEMO", "zdemo.prog.abap"},
		{Include, "ZDEMO_TOP", "zdemo_top.prog.abap"},
		{Class, "/DEMO/CL_X", "#demo#cl_x.clas.abap"},
		{Interface, "ZIF_DEMO", "zif_demo.intf.abap"},
	}
	for _, c := range good {
		if got, err := fileName(c.objType, c.name); err != nil || got != c.want {
			t.Errorf("fileName(%s, %q) = %q, %v", c.objType, c.name, got, err)
		}
	}
	for _, name := range []string{
		"", "..", "../ZDEMO", "ZDEMO/..", `..\ZDEMO`, `ZDEMO\X`, "ZDEMO/X", "/ZDEMO", "/../X",
		"/DEMO/X/Y", "C:ZDEMO", "ZDEMO.X", "ZDEMO X", "ZDEMO\n", "NUL", strings.Repeat("Z", 41),
	} {
		if got, err := fileName(Program, name); err == nil {
			t.Errorf("fileName(%q) = %q, want an error", name, got)
		}
	}
	if _, err := fileName("FUGR", "ZDEMO"); err == nil {
		t.Error("FUGR accepted")
	}
}

func TestConfig(t *testing.T) {
	raw, err := buildConfig("", []string{"parser_error"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"dependencies":[]`, `"useApackDependencies":false`, `"ruleOptionDefaults":true`,
		`"version":"v816"`, `"errorNamespace":"^(LCL_|LCX_|LTCL_|LTH_|TY_|LIF_)"`, `"rules":{"parser_error":true}`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("config lacks %s: %s", want, raw)
		}
	}
	if _, err := buildConfig("v999", nil); err == nil {
		t.Error("unknown ABAP version accepted")
	}
	if _, err := selectRules(Program, []string{"Bad Rule"}); err == nil {
		t.Error("invalid rule name accepted")
	}
	rules, err := selectRules(Include, nil)
	if err != nil || len(rules) != len(defaultRules)-len(notForIncludes) || slices.Contains(rules, "check_syntax") {
		t.Errorf("include rules = %v, %v", rules, err)
	}
}

func TestPins(t *testing.T) {
	for _, platform := range []string{"windows/amd64", "windows/arm64", "linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"} {
		if sum, err := hex.DecodeString(pins[platform]); err != nil || len(sum) != sha256.Size {
			t.Errorf("%s: bad pin %q", platform, pins[platform])
		}
	}
	if got := assetName("windows", "arm64"); got != "zabaplint-go-windows-arm64.exe" {
		t.Errorf("asset name = %q", got)
	}
}
