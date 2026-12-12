package saprfc

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/oisee/open-rfc-go/rfc"
)

// dataWidth is the width of RFC_READ_TABLE's DATA work area (a TAB512).
const dataWidth = 512

// readColumn is one column of the table being read, with the width
// RFC_READ_TABLE gives it in DATA.
type readColumn struct {
	name  string
	width int
}

// readTableInSlices reads a table whose selected row does not fit DATA on a
// release whose RFC_READ_TABLE has no USE_ET_DATA_4_RETURN. It reads the
// columns in slices of at most 512 characters, each slice carrying the table's
// key, and joins the slices by that key. Every slice uses the same WHERE
// clause and row limit; if the slices do not return the same set of keys, it
// fails rather than join rows that may not belong together. The slices are
// separate reads, so a row changed between them can mix old and new values.
func readTableInSlices(ctx context.Context, call callFn, table, where string, fields []string, top int) ([]map[string]string, error) {
	// Widths come from RFC_READ_TABLE itself, for every column, so the key's
	// width is the one DATA gives it too.
	all, err := tableColumns(ctx, call, table)
	if err != nil {
		return nil, err
	}
	width := map[string]int{}
	for _, c := range all {
		width[c.name] = c.width
	}
	cols := all
	if len(fields) > 0 {
		cols = cols[:0:0]
		listed := map[string]bool{}
		for _, f := range fields {
			name := strings.ToUpper(strings.TrimSpace(f))
			w, ok := width[name]
			if !ok {
				return nil, fmt.Errorf("RFC_READ_TABLE %s: no column %s", table, name)
			}
			if listed[name] {
				continue
			}
			listed[name] = true
			cols = append(cols, readColumn{name: name, width: w})
		}
	}
	keyNames, err := tableKey(ctx, call, table)
	if err != nil {
		return nil, err
	}
	keys := make([]readColumn, 0, len(keyNames))
	for _, k := range keyNames {
		w, ok := width[k]
		if !ok {
			return nil, fmt.Errorf("RFC_READ_TABLE %s: key field %s is not readable through RFC_READ_TABLE", table, k)
		}
		keys = append(keys, readColumn{name: k, width: w})
	}
	slices, err := planSlices(table, cols, keys)
	if err != nil {
		return nil, err
	}

	wanted := map[string]bool{}
	for _, c := range cols {
		wanted[c.name] = true
	}
	var order []string
	joined := map[string]map[string]string{}
	for i, slice := range slices {
		rows, err := readTableData(ctx, call, table, where, slice, top)
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, row := range rows {
			k := keyOf(row, keys)
			if seen[k] {
				return nil, fmt.Errorf("RFC_READ_TABLE %s: key %q repeats; cannot join column slices", table, k)
			}
			seen[k] = true
			target, ok := joined[k]
			if i == 0 {
				target = map[string]string{}
				joined[k] = target
				order = append(order, k)
			} else if !ok {
				return nil, sliceMismatch(table)
			}
			for col, v := range row {
				if wanted[col] {
					target[col] = v
				}
			}
		}
		if len(seen) != len(order) {
			return nil, sliceMismatch(table)
		}
	}
	out := make([]map[string]string, 0, len(order))
	for _, k := range order {
		out = append(out, joined[k])
	}
	return out, nil
}

func sliceMismatch(table string) error {
	return fmt.Errorf("RFC_READ_TABLE %s: the column slices returned different rows (each slice is a separate read, and with a row limit and no order they can pick different rows); narrow the columns to fit 512 characters, or select by key in the WHERE clause", table)
}

// tableColumns asks RFC_READ_TABLE (NO_DATA) for every column of the table and
// the width each takes in DATA.
func tableColumns(ctx context.Context, call callFn, table string) ([]readColumn, error) {
	r, err := call(ctx, "RFC_READ_TABLE", rfc.Params{"QUERY_TABLE": table, "NO_DATA": "X"})
	if err != nil {
		return nil, err
	}
	var cols []readColumn
	for _, fr := range r.Table("FIELDS") {
		name := strings.TrimSpace(fmt.Sprint(fr["FIELDNAME"]))
		width, err := strconv.Atoi(strings.TrimSpace(fmt.Sprint(fr["LENGTH"])))
		if err != nil || width < 0 {
			return nil, fmt.Errorf("RFC_READ_TABLE %s: column %s has no usable LENGTH %q", table, name, fr["LENGTH"])
		}
		cols = append(cols, readColumn{name: name, width: width})
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("RFC_READ_TABLE %s: no columns", table)
	}
	return cols, nil
}

// tableKey returns the names of the table's key fields, in order, from
// DDIF_FIELDINFO_GET.
func tableKey(ctx context.Context, call callFn, table string) ([]string, error) {
	r, err := call(ctx, "DDIF_FIELDINFO_GET", rfc.Params{"TABNAME": table})
	if err != nil {
		return nil, fmt.Errorf("DDIF_FIELDINFO_GET %s (key for column slices): %w", table, err)
	}
	var keys []string
	for _, f := range r.Table("DFIES_TAB") {
		if strings.TrimSpace(fmt.Sprint(f["KEYFLAG"])) == "X" {
			keys = append(keys, strings.TrimSpace(fmt.Sprint(f["FIELDNAME"])))
		}
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("RFC_READ_TABLE %s: the row is wider than 512 characters and the table has no key to join column slices on; select fewer columns", table)
	}
	return keys, nil
}

// planSlices groups the columns into field lists that each fit DATA. Every
// slice starts with the key columns; the other columns follow in order.
func planSlices(table string, cols, keys []readColumn) ([][]string, error) {
	isKey := map[string]bool{}
	keyWidth := -1 // n columns take n-1 delimiters
	var keyNames []string
	for _, k := range keys {
		isKey[k.name] = true
		keyWidth += k.width + 1
		keyNames = append(keyNames, k.name)
	}
	if keyWidth > dataWidth {
		return nil, fmt.Errorf("RFC_READ_TABLE %s: the key alone is %d characters wide, more than 512", table, keyWidth)
	}
	var slices [][]string
	current, width := append([]string(nil), keyNames...), keyWidth
	for _, c := range cols {
		if isKey[c.name] {
			continue
		}
		if keyWidth+1+c.width > dataWidth {
			return nil, fmt.Errorf("RFC_READ_TABLE %s: column %s (%d characters) does not fit next to the key in 512 characters", table, c.name, c.width)
		}
		if width+1+c.width > dataWidth {
			slices = append(slices, current)
			current, width = append([]string(nil), keyNames...), keyWidth
		}
		current = append(current, c.name)
		width += 1 + c.width
	}
	if len(slices) == 0 || len(current) > len(keyNames) {
		slices = append(slices, current)
	}
	return slices, nil
}

// readTableData is one plain RFC_READ_TABLE read through DATA.
func readTableData(ctx context.Context, call callFn, table, where string, fields []string, top int) ([]map[string]string, error) {
	in := rfc.Params{"QUERY_TABLE": table, "DELIMITER": "|"}
	if top > 0 {
		in["ROWCOUNT"] = int64(top)
	}
	if strings.TrimSpace(where) != "" {
		lines, err := splitWhereClause(where)
		if err != nil {
			return nil, err
		}
		opts := make([]map[string]any, 0, len(lines))
		for _, l := range lines {
			opts = append(opts, map[string]any{"TEXT": l})
		}
		in["OPTIONS"] = opts
	}
	fs := make([]map[string]any, 0, len(fields))
	for _, f := range fields {
		fs = append(fs, map[string]any{"FIELDNAME": f})
	}
	in["FIELDS"] = fs
	r, err := call(ctx, "RFC_READ_TABLE", in)
	if err != nil {
		return nil, err
	}
	return decodeRows(r), nil
}

func keyOf(row map[string]string, keys []readColumn) string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = row[k.name]
	}
	return strings.Join(parts, "\x00")
}
