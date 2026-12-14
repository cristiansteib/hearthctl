package columns

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// The JSONPath subset kubectl's printer columns use:
//
//	.a.b            fields ({.a.b} and $.a.b work too)
//	['a.b']         a field whose name has dots
//	[0] [-1]        an index
//	[*]             every element (or every value of a map)
//	[?(@.k=="v")]   elements whose field compares ==, != to a string,
//	                number or true/false
type step struct {
	field  string
	index  *int
	all    bool
	filter *filter
}

type filter struct {
	path []step
	op   string
	want any
}

var paths sync.Map // string → []step

func parsePath(p string) ([]step, error) {
	if v, ok := paths.Load(p); ok {
		return v.([]step), nil
	}
	s := strings.TrimSpace(p)
	if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	s = strings.TrimPrefix(s, "$")
	if s == "" || (s[0] != '.' && s[0] != '[') {
		return nil, fmt.Errorf("%q must start with . (like .status.phase)", p)
	}
	steps, rest, err := parseSteps(s, false)
	if err != nil {
		return nil, fmt.Errorf("%q: %w", p, err)
	}
	if rest != "" {
		return nil, fmt.Errorf("%q: unexpected %q", p, rest)
	}
	paths.Store(p, steps)
	return steps, nil
}

// parseSteps reads steps until the input ends, or, inside a filter, until
// an operator or ')'.
func parseSteps(s string, inFilter bool) ([]step, string, error) {
	var steps []step
	for s != "" {
		switch s[0] {
		case '.':
			s = s[1:]
			n := strings.IndexAny(s, ".[=!) ")
			if n < 0 {
				n = len(s)
			}
			if n == 0 {
				return nil, s, fmt.Errorf("empty field name")
			}
			if s[:n] == "*" {
				steps = append(steps, step{all: true})
			} else {
				steps = append(steps, step{field: s[:n]})
			}
			s = s[n:]
		case '[':
			st, rest, err := parseBracket(s)
			if err != nil {
				return nil, s, err
			}
			steps = append(steps, st)
			s = rest
		default:
			if inFilter {
				return steps, s, nil
			}
			return nil, s, fmt.Errorf("unexpected %q", s)
		}
	}
	return steps, s, nil
}

func parseBracket(s string) (step, string, error) {
	switch {
	case strings.HasPrefix(s, "[*]"):
		return step{all: true}, s[3:], nil
	case strings.HasPrefix(s, "['"), strings.HasPrefix(s, `["`):
		q := s[1]
		end := strings.IndexByte(s[2:], q)
		if end < 0 || !strings.HasPrefix(s[2+end+1:], "]") {
			return step{}, s, fmt.Errorf("unterminated %s", s)
		}
		return step{field: s[2 : 2+end]}, s[2+end+2:], nil
	case strings.HasPrefix(s, "[?(@"):
		f, rest, err := parseFilter(s[4:])
		if err != nil {
			return step{}, s, err
		}
		return step{filter: f}, rest, nil
	}
	end := strings.IndexByte(s, ']')
	if end < 0 {
		return step{}, s, fmt.Errorf("unterminated %s", s)
	}
	i, err := strconv.Atoi(strings.TrimSpace(s[1:end]))
	if err != nil {
		return step{}, s, fmt.Errorf("bad index %s", s[:end+1])
	}
	return step{index: &i}, s[end+1:], nil
}

// parseFilter reads `.k=="v")]` (after "[?(@").
func parseFilter(s string) (*filter, string, error) {
	path, rest, err := parseSteps(s, true)
	if err != nil {
		return nil, s, err
	}
	f := &filter{path: path}
	rest = strings.TrimSpace(rest)
	switch {
	case strings.HasPrefix(rest, "=="), strings.HasPrefix(rest, "!="):
		f.op, rest = rest[:2], strings.TrimSpace(rest[2:])
	default:
		return nil, s, fmt.Errorf("filter needs == or != (like [?(@.type==\"Ready\")])")
	}
	end := strings.Index(rest, ")]")
	if end < 0 {
		return nil, s, fmt.Errorf("unterminated filter")
	}
	lit := strings.TrimSpace(rest[:end])
	switch {
	case len(lit) >= 2 && (lit[0] == '"' || lit[0] == '\'') && lit[len(lit)-1] == lit[0]:
		f.want = lit[1 : len(lit)-1]
	case lit == "true" || lit == "false":
		f.want = lit == "true"
	default:
		n, err := strconv.ParseFloat(lit, 64)
		if err != nil {
			return nil, s, fmt.Errorf("filter value %s: want a quoted string, number or true/false", lit)
		}
		f.want = n
	}
	return f, rest[end+2:], nil
}

// JSONPath evaluates path against doc (a Document) and prints the result
// as kubectl's -o jsonpath does: several matches are separated by spaces.
func JSONPath(path string, doc any) (string, error) {
	if _, err := parsePath(path); err != nil {
		return "", err
	}
	v, ok := lookupPath(path, doc)
	if !ok {
		return "", nil
	}
	if l, multi := v.([]any); multi {
		parts := make([]string, len(l))
		for i, x := range l {
			parts[i] = scalar(x)
		}
		return strings.Join(parts, " "), nil
	}
	return scalar(v), nil
}

// lookupPath evaluates p against obj. One match gives the value itself,
// several give a []any, none give false.
func lookupPath(p string, obj any) (any, bool) {
	steps, err := parsePath(p)
	if err != nil {
		return nil, false
	}
	res, multi := walk(steps, []any{obj})
	switch {
	case len(res) == 0:
		return nil, false
	case len(res) == 1 && !multi:
		return res[0], true
	}
	return res, true
}

func walk(steps []step, cur []any) ([]any, bool) {
	multi := false
	for _, st := range steps {
		var next []any
		for _, v := range cur {
			switch {
			case st.field != "":
				if m, ok := v.(map[string]any); ok {
					if x, ok := m[st.field]; ok {
						next = append(next, x)
					}
				}
			case st.index != nil:
				if l, ok := v.([]any); ok {
					i := *st.index
					if i < 0 {
						i += len(l)
					}
					if i >= 0 && i < len(l) {
						next = append(next, l[i])
					}
				}
			case st.all:
				multi = true
				switch t := v.(type) {
				case []any:
					next = append(next, t...)
				case map[string]any:
					for _, x := range t {
						next = append(next, x)
					}
				}
			case st.filter != nil:
				multi = true
				if l, ok := v.([]any); ok {
					for _, x := range l {
						if st.filter.match(x) {
							next = append(next, x)
						}
					}
				}
			}
		}
		cur = next
	}
	return cur, multi
}

func (f *filter) match(v any) bool {
	got, _ := walk(f.path, []any{v})
	eq := len(got) == 1 && equal(got[0], f.want)
	if f.op == "!=" {
		return !eq
	}
	return eq
}

func equal(a, b any) bool {
	if fa, ok := toFloat(a); ok {
		if fb, ok := b.(float64); ok {
			_, isStr := a.(string)
			return !isStr && fa == fb
		}
	}
	return a == b
}
