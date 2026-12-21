package mcp

import (
	"reflect"
	"strings"
	"testing"
)

// read_table takes its fields as a JSON list or as a comma-separated string.
func TestRFCFieldList_Forms(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want []string
	}{
		{"list", []any{"mandt", " Mtext "}, []string{"MANDT", "MTEXT"}},
		{"string", "A,B", []string{"A", "B"}},
		{"padded string", " a , b ,", []string{"A", "B"}},
		{"empty string", "", nil},
		{"missing", nil, nil},
	} {
		got, err := rfcFieldList(tc.in)
		if err != nil {
			t.Errorf("%s: unexpected error %v", tc.name, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: rfcFieldList(%#v) = %#v, want %#v", tc.name, tc.in, got, tc.want)
		}
	}
}

// Any other type is refused, and the error names both accepted forms.
func TestRFCFieldList_RejectsNumber(t *testing.T) {
	_, err := rfcFieldList(float64(5))
	if err == nil {
		t.Fatal("rfcFieldList(5) returned no error")
	}
	for _, want := range []string{`["A","B"]`, `"A,B"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}
