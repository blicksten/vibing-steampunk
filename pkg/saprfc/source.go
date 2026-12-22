package saprfc

import (
	"context"
	"fmt"
	"strings"

	"github.com/oisee/open-rfc-go/rfc"
)

// Source is the text of one repository object read over RFC.
type Source struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Include string   `json:"include,omitempty"` // the program the lines come from
	Lines   []string `json:"lines"`
}

// classSections are the class-pool includes a section name selects. The
// method implementations are read one by one with type METH.
var classSections = map[string]string{
	"CU": "CU", "PUBLIC": "CU",
	"CO": "CO", "PROTECTED": "CO",
	"CI": "CI", "PRIVATE": "CI",
	"CCDEF": "CCDEF", "CCIMP": "CCIMP", "CCMAC": "CCMAC", "CCAU": "CCAU", "CP": "CP",
}

// ReadSource reads source code without ADT, through function modules that only
// read and that SAP_BASIS 7.00 already has:
//
//	PROG, INCL   RPY_PROGRAM_READ
//	FUNC         RPY_FUNCTIONMODULE_READ_NEW
//	METH         SIW_RFC_READ_METHOD_SOURCE (name is the class, sub the method)
//	CLAS         a class-pool include through RPY_PROGRAM_READ (sub is the
//	             section: CU public, CO protected, CI private, CCDEF, CCIMP,
//	             CCMAC, CCAU, CP; default CU)
//	INTF         the interface-pool include IU through RPY_PROGRAM_READ
func ReadSource(ctx context.Context, c *rfc.Client, kind, name, sub string) (*Source, error) {
	return readSource(ctx, clientCall(c), kind, name, sub)
}

// ValidateSource checks a source request without contacting SAP, so a wrong
// type or section costs no logon.
func ValidateSource(kind, name, sub string) error {
	kind = strings.ToUpper(strings.TrimSpace(kind))
	sub = strings.ToUpper(strings.TrimSpace(sub))
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("source needs an object name")
	}
	switch kind {
	case "PROG", "INCL", "FUNC", "INTF":
		return nil
	case "METH":
		if sub == "" {
			return fmt.Errorf("METH needs the method name next to the class")
		}
		return nil
	case "CLAS":
		if _, ok := classSections[sub]; sub != "" && !ok {
			return fmt.Errorf("unknown class section %q (CU, CO, CI, CCDEF, CCIMP, CCMAC, CCAU, CP)", sub)
		}
		return nil
	}
	return fmt.Errorf("unknown source type %q (PROG, INCL, FUNC, METH, CLAS, INTF)", kind)
}

func readSource(ctx context.Context, call callFn, kind, name, sub string) (*Source, error) {
	if err := ValidateSource(kind, name, sub); err != nil {
		return nil, err
	}
	kind = strings.ToUpper(strings.TrimSpace(kind))
	name = strings.ToUpper(strings.TrimSpace(name))
	sub = strings.ToUpper(strings.TrimSpace(sub))
	src := &Source{Type: kind, Name: name}
	var err error
	switch kind {
	case "PROG", "INCL":
		src.Include = name
		src.Lines, err = programLines(ctx, call, name)
	case "FUNC":
		src.Lines, err = functionLines(ctx, call, name)
	case "METH":
		src.Include, src.Lines, err = methodLines(ctx, call, name, sub)
	case "CLAS":
		if sub == "" {
			sub = "CU"
		}
		src.Include = poolInclude(name, classSections[sub])
		src.Lines, err = programLines(ctx, call, src.Include)
	case "INTF":
		src.Include = poolInclude(name, "IU")
		src.Lines, err = programLines(ctx, call, src.Include)
	}
	if err != nil {
		return nil, err
	}
	return src, nil
}

// poolInclude names an include of a class or interface pool: the name padded
// with '=' to 30 characters, then the suffix (CL_X=====...CU).
func poolInclude(name, suffix string) string {
	if len(name) < 30 {
		name += strings.Repeat("=", 30-len(name))
	}
	return name + suffix
}

func programLines(ctx context.Context, call callFn, program string) ([]string, error) {
	r, err := call(ctx, "RPY_PROGRAM_READ", rfc.Params{"PROGRAM_NAME": program, "WITH_LOWERCASE": "X"})
	if err != nil {
		return nil, fmt.Errorf("RPY_PROGRAM_READ %s: %w", program, err)
	}
	if lines := tableLines(r, "SOURCE_EXTENDED"); len(lines) > 0 {
		return lines, nil
	}
	return tableLines(r, "SOURCE"), nil
}

func functionLines(ctx context.Context, call callFn, fm string) ([]string, error) {
	r, err := call(ctx, "RPY_FUNCTIONMODULE_READ_NEW", rfc.Params{"FUNCTIONNAME": fm})
	if err != nil {
		return nil, fmt.Errorf("RPY_FUNCTIONMODULE_READ_NEW %s: %w", fm, err)
	}
	// NEW_SOURCE (a table of strings) where the release has it, else SOURCE.
	if lines := tableLines(r, "NEW_SOURCE"); len(lines) > 0 {
		return lines, nil
	}
	return tableLines(r, "SOURCE"), nil
}

func methodLines(ctx context.Context, call callFn, class, method string) (string, []string, error) {
	r, err := call(ctx, "SIW_RFC_READ_METHOD_SOURCE", rfc.Params{"I_CLSNAME": class, "I_METHODNAME": method})
	if err != nil {
		return "", nil, fmt.Errorf("SIW_RFC_READ_METHOD_SOURCE %s=>%s: %w", class, method, err)
	}
	return str(r.Get("E_INCNAME")), tableLines(r, "E_TAB_CODE"), nil
}

// sourceLine is one source line without trailing blanks; a missing value is an
// empty line, not the word "<nil>". Leading blanks are indentation and stay.
func sourceLine(v any) string {
	if v == nil {
		return ""
	}
	return strings.TrimRight(fmt.Sprint(v), " ")
}

// tableLines reads a table of source lines whichever way the result carries
// it: rows with a LINE column, or a list of plain strings (a table whose line
// is a data element).
func tableLines(r exports, name string) []string {
	var out []string
	for _, row := range r.Table(name) {
		out = append(out, sourceLine(row["LINE"]))
	}
	if len(out) > 0 {
		return out
	}
	if list, ok := r.Get(name).([]any); ok {
		for _, v := range list {
			out = append(out, sourceLine(v))
		}
	}
	return out
}
