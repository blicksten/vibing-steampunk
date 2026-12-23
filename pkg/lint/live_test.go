package lint

import (
	"context"
	"os"
	"slices"
	"testing"
)

// TestLive runs the real program on synthetic source. Set VSP_ABAPLINT to the
// full path of the pinned zabaplint-go to run it.
func TestLive(t *testing.T) {
	if os.Getenv(EnvProgram) == "" {
		t.Skip(EnvProgram + " is not set")
	}
	run := func(t *testing.T, in Input) *Result {
		t.Helper()
		res, err := Lint(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.RulesNotRun) != 0 && len(in.Rules) == 0 {
			t.Errorf("default rules not run: %v", res.RulesNotRun)
		}
		return res
	}

	t.Run("select in loop", func(t *testing.T) {
		res := run(t, Input{Type: Program, Name: "ZDEMO_LOOP", Source: `REPORT zdemo_loop.
SELECT mandt FROM t000 INTO TABLE @DATA(lt_client).
LOOP AT lt_client INTO DATA(ls_client).
  SELECT SINGLE mtext FROM t000 INTO @DATA(lv_text) WHERE mandt = @ls_client-mandt.
  WRITE lv_text.
ENDLOOP.
`})
		for _, f := range res.Findings {
			if f.Rule == "db_operation_in_loop" && f.Line == 4 {
				return
			}
		}
		t.Errorf("no db_operation_in_loop at line 4: %+v", res.Findings)
	})

	t.Run("clean", func(t *testing.T) {
		sources := []Input{
			{Type: Program, Name: "ZDEMO_CLEAN", Source: "REPORT zdemo_clean.\nDATA(lv_a) = 1.\nFINAL(lv_b) = lv_a + 1.\nWRITE lv_b.\n"},
			{Type: Include, Name: "ZDEMO_INCL", Source: "FORM demo.\n  gv_total = gv_total + 1.\nENDFORM.\n"},
			{Type: Interface, Name: "ZIF_DEMO", Source: "INTERFACE zif_demo PUBLIC.\n  METHODS run.\nENDINTERFACE.\n"},
			{Type: Class, Name: "/DEMO/CL_X", Source: "CLASS /demo/cl_x DEFINITION PUBLIC FINAL CREATE PUBLIC.\n  PUBLIC SECTION.\n    METHODS run.\nENDCLASS.\nCLASS /demo/cl_x IMPLEMENTATION.\n  METHOD run.\n  ENDMETHOD.\nENDCLASS.\n"},
		}
		for _, in := range sources {
			if res := run(t, in); len(res.Findings) != 0 {
				t.Errorf("%s: %+v", in.Name, res.Findings)
			}
		}
	})

	t.Run("findings by object type", func(t *testing.T) {
		cases := []struct {
			in   Input
			rule string
			line int
		}{
			{Input{Type: Class, Name: "ZCL_DEMO", Source: "CLASS zcl_demo DEFINITION PUBLIC FINAL CREATE PUBLIC.\n  PUBLIC SECTION.\n    METHODS run.\nENDCLASS.\nCLASS zcl_demo IMPLEMENTATION.\n  METHOD run.\n    DATA lv_unused TYPE i.\n  ENDMETHOD.\nENDCLASS.\n"}, "unused_variables", 7},
			{Input{Type: Interface, Name: "ZIF_DEMO", Source: "INTERFACE zif_demo PUBLIC.\n  METHODS run IMPORTING iv TYPE ty_missing.\nENDINTERFACE.\n"}, "unknown_types", 2},
			{Input{Type: Include, Name: "ZDEMO_INCL", Source: "FORM demo.\n  MOVE 1 TO gv_total.\nENDFORM.\n"}, "obsolete_statement", 2},
			{Input{Type: Program, Name: "ZDEMO_LCX", Source: "REPORT zdemo_lcx.\nDATA lo TYPE REF TO lcx_missing.\nWRITE sy-subrc.\n"}, "unknown_types", 2},
			{Input{Type: Program, Name: "ZDEMO_LTH", Source: "REPORT zdemo_lth.\nlth_missing=>run( ).\n"}, "check_syntax", 2},
		}
		for _, c := range cases {
			res := run(t, c.in)
			if !slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Rule == c.rule && f.Line == c.line }) {
				t.Errorf("%s: no %s at line %d: %+v", c.in.Name, c.rule, c.line, res.Findings)
			}
		}
	})

	t.Run("versions and unknown rule", func(t *testing.T) {
		in := Input{Type: Program, Name: "ZDEMO", Source: "REPORT zdemo.\nDATA(lv_a) = 1.\nWRITE lv_a.\n"}
		in.ABAPVersion = "v702"
		if res := run(t, in); len(res.Findings) == 0 {
			t.Error("v702 accepted an inline declaration")
		}
		in.ABAPVersion, in.Rules = "v740sp02", []string{"parser_error", "no_such_rule"}
		res := run(t, in)
		if len(res.Findings) != 0 || len(res.RulesNotRun) != 1 || res.RulesNotRun[0] != "no_such_rule" {
			t.Errorf("findings %+v, not run %v", res.Findings, res.RulesNotRun)
		}
	})
}
