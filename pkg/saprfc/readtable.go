package saprfc

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/oisee/open-rfc-go/rfc"
)

// optionsLineLen is the width of RFC_READ_TABLE's OPTIONS-TEXT field (RFC_DB_OPT
// is a CHAR 72). A longer WHERE clause has to be spread over several rows.
const optionsLineLen = 72

// ReadTable runs RFC_READ_TABLE and returns each row as a column->value map.
//
// Two quirks of the classic FM are handled here:
//
//   - The WHERE clause is split over as many OPTIONS rows as it needs. ABAP
//     joins the rows with a blank when it builds the dynamic condition, so a
//     token must never straddle a row boundary; see splitWhereClause.
//   - The classic DATA output is a TAB512, so wide tables raise
//     DATA_BUFFER_EXCEEDED. On that exception the call is retried with
//     USE_ET_DATA_4_RETURN = 'X', which returns the rows in ET_DATA, whose line
//     type is a STRING and therefore has no width limit.
func ReadTable(ctx context.Context, client *rfc.Client, table, where string, fields []string, top int) ([]map[string]string, error) {
	return readTable(ctx, clientCall(client), table, where, fields, top)
}

// exports is what a call returns; rfc.Result is one.
type exports interface {
	Get(name string) any
	Table(name string) []map[string]any
}

// callFn calls a function module. Tests pass a fake in its place.
type callFn func(ctx context.Context, fm string, in rfc.Params) (exports, error)

func clientCall(c *rfc.Client) callFn {
	return func(ctx context.Context, fm string, in rfc.Params) (exports, error) {
		return c.Call(ctx, fm, in)
	}
}

func readTable(ctx context.Context, call callFn, table, where string, fields []string, top int) ([]map[string]string, error) {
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
	if len(fields) > 0 {
		fs := make([]map[string]any, 0, len(fields))
		for _, f := range fields {
			fs = append(fs, map[string]any{"FIELDNAME": f})
		}
		in["FIELDS"] = fs
	}

	r, err := call(ctx, "RFC_READ_TABLE", in)
	if err != nil {
		var exc *rfc.ABAPException
		if !errors.As(err, &exc) || exc.Key != "DATA_BUFFER_EXCEEDED" {
			return nil, err
		}
		// The row is wider than the 512-byte DATA work area: ask for ET_DATA,
		// whose line type is a STRING.
		in["USE_ET_DATA_4_RETURN"] = "X"
		r, err = call(ctx, "RFC_READ_TABLE", in)
		if errors.Is(err, rfc.ErrUnknownParameter) {
			// Older releases (SAP_BASIS 7.00, for one) have no ET_DATA: read
			// the columns in slices that fit DATA and join them by key.
			return readTableInSlices(ctx, call, table, where, fields, top)
		}
		if err != nil {
			return nil, err
		}
	}

	return decodeRows(r), nil
}

// dataColumn is one column of an RFC_READ_TABLE answer: its name and, when the
// answer gives them, its position and width in the data line (characters).
type dataColumn struct {
	name           string
	offset, length int
	positioned     bool
}

// decodeRows turns an RFC_READ_TABLE answer into column->value maps. Each
// column is cut at the OFFSET and LENGTH the FIELDS table gives it, so a value
// that contains the delimiter stays whole. A line is split at the delimiter
// instead when FIELDS has no positions, or when the line does not carry the
// delimiter where the positions say it should.
func decodeRows(r exports) []map[string]string {
	var cols []dataColumn
	for _, fr := range r.Table("FIELDS") {
		c := dataColumn{name: strings.TrimSpace(fmt.Sprint(fr["FIELDNAME"]))}
		off, oerr := strconv.Atoi(strings.TrimSpace(fmt.Sprint(fr["OFFSET"])))
		length, lerr := strconv.Atoi(strings.TrimSpace(fmt.Sprint(fr["LENGTH"])))
		if oerr == nil && lerr == nil && off >= 0 && length >= 0 {
			c.offset, c.length, c.positioned = off, length, true
		}
		cols = append(cols, c)
	}
	// ET_DATA is filled instead of DATA when the fallback kicked in.
	rows, field := r.Table("DATA"), "WA"
	if len(rows) == 0 {
		if et := r.Table("ET_DATA"); len(et) > 0 {
			rows, field = et, "LINE"
		}
	}
	out := make([]map[string]string, 0, len(rows))
	for _, dr := range rows {
		line := fmt.Sprint(dr[field])
		row, ok := cutAtPositions(line, cols)
		if !ok {
			row = splitAtDelimiter(line, cols)
		}
		out = append(out, row)
	}
	return out
}

// cutAtPositions cuts a data line at the columns' positions. It refuses (false)
// when a column has no position or the delimiter is not where it should be.
func cutAtPositions(line string, cols []dataColumn) (map[string]string, bool) {
	runes := []rune(line)
	row := make(map[string]string, len(cols))
	for i, c := range cols {
		if !c.positioned {
			return nil, false
		}
		if i > 0 && (c.offset == 0 || (c.offset-1 < len(runes) && runes[c.offset-1] != '|')) {
			return nil, false
		}
		start, end := c.offset, c.offset+c.length
		if start > len(runes) {
			start = len(runes)
		}
		if end > len(runes) {
			end = len(runes)
		}
		row[c.name] = strings.TrimRight(string(runes[start:end]), " ")
	}
	return row, true
}

// splitAtDelimiter splits a data line at every delimiter.
func splitAtDelimiter(line string, cols []dataColumn) map[string]string {
	parts := strings.Split(line, "|")
	row := make(map[string]string, len(cols))
	for i, c := range cols {
		if i < len(parts) {
			row[c.name] = strings.TrimRight(parts[i], " ")
		}
	}
	return row
}

// splitWhereClause breaks a WHERE clause into OPTIONS rows of at most 72
// characters, never cutting a token in half.
//
// RFC_READ_TABLE hands OPTIONS to a dynamic SELECT ... WHERE (itab), where ABAP
// concatenates the rows with a blank between them — which is also why a token
// may not span two rows. The separating whitespace is therefore dropped at a
// break (it would be lost anyway: OPTIONS-TEXT is a CHAR 72 and pads with
// blanks), and joining the rows back with a single blank reproduces the clause.
//
// A single token longer than 72 characters cannot be expressed at all; that is
// reported rather than silently truncated.
func splitWhereClause(where string) ([]string, error) {
	if where == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(where) <= optionsLineLen {
		return []string{where}, nil
	}
	tokens, err := whereTokens(where)
	if err != nil {
		return nil, err
	}
	var lines []string
	var cur string
	for _, tok := range tokens {
		n := utf8.RuneCountInString(tok)
		if n > optionsLineLen {
			return nil, fmt.Errorf("WHERE clause cannot be split: token %q is longer than the %d-character OPTIONS line", tok, optionsLineLen)
		}
		switch {
		case cur == "":
			cur = tok
		case utf8.RuneCountInString(cur)+1+n <= optionsLineLen:
			cur += " " + tok
		default:
			lines = append(lines, cur)
			cur = tok
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return lines, nil
}

// whereTokens splits a WHERE clause at whitespace outside quoted literals. A
// literal in single quotes (a doubled quote stands for one quote inside it) is
// one token with its blanks kept, so 'A  B' still matches "A  B".
func whereTokens(where string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	runes := []rune(where)
	inLiteral := false
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case inLiteral:
			cur.WriteRune(r)
			if r == '\'' {
				if i+1 < len(runes) && runes[i+1] == '\'' {
					cur.WriteRune('\'')
					i++
				} else {
					inLiteral = false
				}
			}
		case r == '\'':
			inLiteral = true
			cur.WriteRune(r)
		case unicode.IsSpace(r):
			if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if inLiteral {
		return nil, fmt.Errorf("WHERE clause has an unterminated literal")
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens, nil
}
