package saprfc

import (
	"strings"
	"testing"
)

// A literal's blanks are data: splitting a long clause must not collapse them.
func TestSplitWhereClauseKeepsBlanksInsideLiterals(t *testing.T) {
	literal := "'TWO  SPACES AND  MORE'"
	where := "OBJ_NAME LIKE 'ZDEMO_%' AND DEVCLASS = '$TMP' AND OBJECT = 'PROG' AND TEXT = " + literal
	rows, err := splitWhereClause(where)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) < 2 {
		t.Fatalf("expected a split, got %q", rows)
	}
	if !strings.Contains(strings.Join(rows, " "), literal) {
		t.Fatalf("literal changed: %q", rows)
	}
	// A quote inside a literal is doubled and does not end it.
	rows, err = splitWhereClause("OBJ_NAME LIKE 'ZDEMO_%' AND DEVCLASS = '$TMP' AND TEXT = 'IT''S  HERE' AND OBJECT = 'PROG'")
	if err != nil || !strings.Contains(strings.Join(rows, " "), "'IT''S  HERE'") {
		t.Fatalf("rows = %q, err = %v", rows, err)
	}
	if _, err := splitWhereClause(strings.Repeat("A = 'B' AND ", 7) + "C = 'unterminated"); err == nil {
		t.Fatal("an unterminated literal was accepted")
	}
}

// A value that contains the delimiter stays whole when FIELDS gives positions.
func TestDecodeRowsCutsAtPositions(t *testing.T) {
	r := fakeExports{tables: map[string][]map[string]any{
		"FIELDS": {
			{"FIELDNAME": "ID", "OFFSET": "000000", "LENGTH": "000004"},
			{"FIELDNAME": "TEXT", "OFFSET": "000005", "LENGTH": "000010"},
			{"FIELDNAME": "FLAG", "OFFSET": "000016", "LENGTH": "000001"},
		},
		"DATA": {
			{"WA": "0001|a|b       |X"},
			{"WA": "0002|Привет    | "},
		},
	}}
	rows := decodeRows(r)
	if rows[0]["ID"] != "0001" || rows[0]["TEXT"] != "a|b" || rows[0]["FLAG"] != "X" {
		t.Fatalf("row 0 = %v", rows[0])
	}
	if rows[1]["TEXT"] != "Привет" || rows[1]["FLAG"] != "" {
		t.Fatalf("row 1 = %v", rows[1])
	}
}

// Without positions, or when the delimiter is not where they say, the line is
// split at the delimiter as before.
func TestDecodeRowsFallsBackToTheDelimiter(t *testing.T) {
	noPositions := fakeExports{tables: map[string][]map[string]any{
		"FIELDS": {{"FIELDNAME": "A"}, {"FIELDNAME": "B"}},
		"DATA":   {{"WA": "x|y"}},
	}}
	if rows := decodeRows(noPositions); rows[0]["A"] != "x" || rows[0]["B"] != "y" {
		t.Fatalf("rows = %v", rows)
	}
	// Positions that leave out the delimiter: the check at offset-1 fails.
	gapless := fakeExports{tables: map[string][]map[string]any{
		"FIELDS": {
			{"FIELDNAME": "A", "OFFSET": "000000", "LENGTH": "000003"},
			{"FIELDNAME": "B", "OFFSET": "000003", "LENGTH": "000003"},
		},
		"DATA": {{"WA": "abc|def"}},
	}}
	if rows := decodeRows(gapless); rows[0]["A"] != "abc" || rows[0]["B"] != "def" {
		t.Fatalf("rows = %v", rows)
	}
}

// SAP trims trailing blanks, so a line can end before the last columns'
// positions: the leading columns keep their values and the trailing ones are
// empty.
func TestDecodeRowsShortLineGivesEmptyTrailingColumns(t *testing.T) {
	r := fakeExports{tables: map[string][]map[string]any{
		"FIELDS": {
			{"FIELDNAME": "ID", "OFFSET": "000000", "LENGTH": "000004"},
			{"FIELDNAME": "TEXT", "OFFSET": "000005", "LENGTH": "000010"},
			{"FIELDNAME": "FLAG", "OFFSET": "000016", "LENGTH": "000001"},
		},
		"DATA": {
			{"WA": "0003|abc"},
			{"WA": "0004"},
		},
	}}
	rows := decodeRows(r)
	want := []map[string]string{
		{"ID": "0003", "TEXT": "abc", "FLAG": ""},
		{"ID": "0004", "TEXT": "", "FLAG": ""},
	}
	for i, w := range want {
		for k, v := range w {
			got, ok := rows[i][k]
			if !ok || got != v {
				t.Fatalf("row %d = %v, want %v", i, rows[i], w)
			}
		}
	}
}
