package saprfc

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/oisee/open-rfc-go/rfc"
)

// sourceExports carries both shapes a source table comes in.
type sourceExports struct {
	tables  map[string][]map[string]any
	scalars map[string]any
}

func (s sourceExports) Get(name string) any                { return s.scalars[name] }
func (s sourceExports) Table(name string) []map[string]any { return s.tables[name] }

type fakeSource struct {
	calls []string
	in    rfc.Params
}

func (f *fakeSource) call(_ context.Context, fm string, in rfc.Params) (exports, error) {
	f.calls = append(f.calls, fm)
	f.in = in
	switch fm {
	case "RPY_PROGRAM_READ":
		return sourceExports{tables: map[string][]map[string]any{
			"SOURCE_EXTENDED": {{"LINE": "REPORT " + fmt.Sprint(in["PROGRAM_NAME"]) + ".  "}, {"LINE": "WRITE 'X'."}},
		}}, nil
	case "RPY_FUNCTIONMODULE_READ_NEW":
		// SAP_BASIS 7.00: SOURCE rows, no NEW_SOURCE.
		return sourceExports{tables: map[string][]map[string]any{"SOURCE": {{"LINE": "FUNCTION Z_DEMO."}, {"LINE": "ENDFUNCTION."}}}}, nil
	case "SIW_RFC_READ_METHOD_SOURCE":
		return sourceExports{scalars: map[string]any{
			"E_INCNAME":  "ZCL_DEMO=======================CM001",
			"E_TAB_CODE": []any{"method RUN.", "endmethod."},
		}}, nil
	}
	return nil, errors.New("unexpected " + fm)
}

func TestReadSourceByType(t *testing.T) {
	cases := []struct {
		kind, name, sub string
		fm, include     string
		first           string
	}{
		{"prog", "zdemo", "", "RPY_PROGRAM_READ", "ZDEMO", "REPORT ZDEMO."},
		{"FUNC", "Z_DEMO", "", "RPY_FUNCTIONMODULE_READ_NEW", "", "FUNCTION Z_DEMO."},
		{"METH", "ZCL_DEMO", "run", "SIW_RFC_READ_METHOD_SOURCE", "ZCL_DEMO=======================CM001", "method RUN."},
		{"CLAS", "ZCL_DEMO", "", "RPY_PROGRAM_READ", "ZCL_DEMO======================CU", "REPORT ZCL_DEMO======================CU."},
		{"CLAS", "ZCL_DEMO", "private", "RPY_PROGRAM_READ", "ZCL_DEMO======================CI", ""},
		{"INTF", "ZIF_DEMO", "", "RPY_PROGRAM_READ", "ZIF_DEMO======================IU", ""},
	}
	for _, tc := range cases {
		f := &fakeSource{}
		src, err := readSource(context.Background(), f.call, tc.kind, tc.name, tc.sub)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.kind, tc.name, err)
		}
		if len(f.calls) != 1 || f.calls[0] != tc.fm || src.Include != tc.include || len(src.Lines) != 2 {
			t.Fatalf("%s %s: calls %v, source %+v", tc.kind, tc.name, f.calls, src)
		}
		if tc.first != "" && src.Lines[0] != tc.first {
			t.Errorf("%s %s: first line %q, want %q", tc.kind, tc.name, src.Lines[0], tc.first)
		}
	}
}

func TestSourceMissingFieldsAreEmptyNotNil(t *testing.T) {
	rows := sourceExports{tables: map[string][]map[string]any{
		"SOURCE": {{"LINE": "  WRITE 'X'.  "}, {}, {"LINE": nil}},
	}}
	got := tableLines(rows, "SOURCE")
	want := []string{"  WRITE 'X'.", "", ""}
	if fmt.Sprint(got) != fmt.Sprint(want) || len(got) != len(want) {
		t.Fatalf("rows: got %q, want %q", got, want)
	}
	list := sourceExports{scalars: map[string]any{"E_TAB_CODE": []any{"method RUN.", nil}}}
	if got := tableLines(list, "E_TAB_CODE"); len(got) != 2 || got[1] != "" {
		t.Fatalf("list: got %q", got)
	}

	noInclude := func(_ context.Context, _ string, _ rfc.Params) (exports, error) {
		return sourceExports{scalars: map[string]any{"E_TAB_CODE": []any{"method RUN."}}}, nil
	}
	inc, lines, err := methodLines(context.Background(), noInclude, "ZCL_DEMO", "RUN")
	if err != nil || inc != "" || len(lines) != 1 {
		t.Fatalf("missing E_INCNAME: include %q, lines %q, err %v", inc, lines, err)
	}
}

func TestReadSourceRefusesWhatItCannotRead(t *testing.T) {
	f := &fakeSource{}
	for _, tc := range [][3]string{{"TABL", "T000", ""}, {"METH", "ZCL_DEMO", ""}, {"CLAS", "ZCL_DEMO", "XX"}, {"PROG", "", ""}} {
		if _, err := readSource(context.Background(), f.call, tc[0], tc[1], tc[2]); err == nil {
			t.Errorf("%v accepted", tc)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls made: %v", f.calls)
	}
	for _, tc := range [][3]string{{"TABL", "T000", ""}, {"METH", "ZCL_DEMO", ""}, {"CLAS", "ZCL_DEMO", "XX"}, {"PROG", " ", ""}} {
		if ValidateSource(tc[0], tc[1], tc[2]) == nil {
			t.Errorf("ValidateSource accepted %v", tc)
		}
	}
	if err := ValidateSource("clas", "ZCL_DEMO", "private"); err != nil {
		t.Errorf("ValidateSource refused a valid request: %v", err)
	}
}
