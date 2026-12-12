package saprfc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/oisee/open-rfc-go/rfc"
)

// wideTable is an RFC_READ_TABLE that behaves like SAP_BASIS 7.00: DATA is
// 512 characters, a wider selection raises DATA_BUFFER_EXCEEDED, and there
// is no USE_ET_DATA_4_RETURN.
type wideTable struct {
	cols  []readColumn
	keys  []string
	rows  []map[string]string
	order func([]map[string]string) []map[string]string // row order per read, nil keeps it
	calls []string
}

func (w *wideTable) call(_ context.Context, fm string, in rfc.Params) (exports, error) {
	w.calls = append(w.calls, fm)
	switch fm {
	case "DDIF_FIELDINFO_GET":
		var dfies []map[string]any
		for _, c := range w.cols {
			key := ""
			for _, k := range w.keys {
				if k == c.name {
					key = "X"
				}
			}
			dfies = append(dfies, map[string]any{"FIELDNAME": c.name, "KEYFLAG": key})
		}
		return fakeExports{tables: map[string][]map[string]any{"DFIES_TAB": dfies}}, nil
	case "RFC_READ_TABLE":
	default:
		return nil, errors.New("unexpected " + fm)
	}
	if _, ok := in["USE_ET_DATA_4_RETURN"]; ok {
		return nil, fmt.Errorf("%w: RFC_READ_TABLE.USE_ET_DATA_4_RETURN", rfc.ErrUnknownParameter)
	}
	selected := w.cols
	if fs, ok := in["FIELDS"].([]map[string]any); ok && len(fs) > 0 {
		selected = nil
		for _, f := range fs {
			for _, c := range w.cols {
				if c.name == fmt.Sprint(f["FIELDNAME"]) {
					selected = append(selected, c)
				}
			}
		}
	}
	var fields []map[string]any
	width := -1
	for _, c := range selected {
		fields = append(fields, map[string]any{"FIELDNAME": c.name, "LENGTH": fmt.Sprintf("%06d", c.width)})
		width += c.width + 1
	}
	if in["NO_DATA"] == "X" {
		return fakeExports{tables: map[string][]map[string]any{"FIELDS": fields}}, nil
	}
	if width > dataWidth {
		return nil, &rfc.ABAPException{Key: "DATA_BUFFER_EXCEEDED"}
	}
	rows := w.rows
	if w.order != nil {
		rows = w.order(rows)
	}
	if n, ok := in["ROWCOUNT"].(int64); ok && int(n) < len(rows) {
		rows = rows[:n]
	}
	var data []map[string]any
	for _, r := range rows {
		parts := make([]string, 0, len(selected))
		for _, c := range selected {
			parts = append(parts, fmt.Sprintf("%-*s", c.width, r[c.name]))
		}
		data = append(data, map[string]any{"WA": strings.Join(parts, "|")})
	}
	return fakeExports{tables: map[string][]map[string]any{"DATA": data, "FIELDS": fields}}, nil
}

// jobsTable is a TBTCO-like table: a two-field key and 900 characters of text.
func jobsTable() *wideTable {
	return &wideTable{
		cols: []readColumn{{"JOBNAME", 32}, {"JOBCOUNT", 8}, {"STATUS", 1}, {"NOTE1", 300}, {"NOTE2", 300}, {"NOTE3", 300}},
		keys: []string{"JOBNAME", "JOBCOUNT"},
		rows: []map[string]string{
			{"JOBNAME": "JOB_A", "JOBCOUNT": "00000001", "STATUS": "F", "NOTE1": "a1", "NOTE2": "a2", "NOTE3": "a3"},
			{"JOBNAME": "JOB_B", "JOBCOUNT": "00000002", "STATUS": "A", "NOTE1": "b1", "NOTE2": "b2", "NOTE3": "b3"},
		},
	}
}

func TestReadTableJoinsColumnSlicesWithoutETData(t *testing.T) {
	w := jobsTable()
	rows, err := readTable(context.Background(), w.call, "TBTCO", "", nil, 0)
	if err != nil {
		t.Fatalf("readTable: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d", len(rows))
	}
	for i, want := range w.rows {
		for col, v := range want {
			if rows[i][col] != v {
				t.Errorf("row %d %s = %q, want %q", i, col, rows[i][col], v)
			}
		}
		if len(rows[i]) != len(w.cols) {
			t.Errorf("row %d has %d columns, want %d", i, len(rows[i]), len(w.cols))
		}
	}
}

func TestReadTableSlicesKeepOnlyRequestedColumns(t *testing.T) {
	w := jobsTable()
	rows, err := readTable(context.Background(), w.call, "TBTCO", "", []string{"STATUS", "NOTE1", "NOTE2", "NOTE3"}, 1)
	if err != nil {
		t.Fatalf("readTable: %v", err)
	}
	if len(rows) != 1 || len(rows[0]) != 4 || rows[0]["NOTE3"] != "a3" || rows[0]["JOBNAME"] != "" {
		t.Fatalf("rows = %v", rows)
	}
}

func TestReadTableSlicesRefuseRowsThatDoNotLineUp(t *testing.T) {
	w := jobsTable()
	reads := 0
	w.order = func(rows []map[string]string) []map[string]string {
		reads++
		if reads > 1 { // a later slice sees another first row
			return []map[string]string{rows[1], rows[0]}
		}
		return rows
	}
	_, err := readTable(context.Background(), w.call, "TBTCO", "", nil, 1)
	if err == nil || !strings.Contains(err.Error(), "different rows") {
		t.Fatalf("err = %v; want the slice mismatch refused", err)
	}
}

func TestReadTableSlicesNeedAKey(t *testing.T) {
	w := jobsTable()
	w.keys = nil
	_, err := readTable(context.Background(), w.call, "TBTCO", "", nil, 0)
	if err == nil || !strings.Contains(err.Error(), "no key") {
		t.Fatalf("err = %v", err)
	}
}

func TestReadTableSlicesRefuseARepeatedKey(t *testing.T) {
	w := jobsTable()
	w.rows = append(w.rows, w.rows[0])
	_, err := readTable(context.Background(), w.call, "TBTCO", "", nil, 0)
	if err == nil || !strings.Contains(err.Error(), "repeats") {
		t.Fatalf("err = %v", err)
	}
}

func TestReadTableSlicesTakeEachColumnOnce(t *testing.T) {
	w := jobsTable()
	rows, err := readTable(context.Background(), w.call, "TBTCO", "", []string{"NOTE1", "note1", "NOTE2", "NOTE3"}, 0)
	if err != nil {
		t.Fatalf("readTable: %v", err)
	}
	if len(rows) != 2 || len(rows[0]) != 3 || rows[1]["NOTE1"] != "b1" {
		t.Fatalf("rows = %v", rows)
	}
}

func TestPlanSlicesFitData(t *testing.T) {
	cols := []readColumn{{"K", 10}, {"A", 300}, {"B", 300}, {"C", 100}}
	keys := []readColumn{{"K", 10}}
	slices, err := planSlices("T", cols, keys)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(slices) != "[[K A] [K B C]]" {
		t.Fatalf("slices = %v", slices)
	}
	if _, err := planSlices("T", []readColumn{{"K", 10}, {"HUGE", 600}}, keys); err == nil {
		t.Fatal("a column wider than DATA was accepted")
	}
}
