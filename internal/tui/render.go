package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// renderDetails pretty-prints controller-specific details (arbitrary JSON) as
// a key/value tree; arrays of flat objects become tables.
func renderDetails(st styles, raw json.RawMessage, width int) []string {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return []string{st.dim.Render("  (none)")}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return []string{"  " + truncate(string(raw), width-2)}
	}
	var out []string
	walk(st, &out, "  ", v, width)
	return out
}

func walk(st styles, out *[]string, ind string, v any, width int) {
	switch t := v.(type) {
	case map[string]any:
		keys := sortedKeys(t)
		for _, k := range keys {
			switch c := t[k].(type) {
			case map[string]any:
				*out = append(*out, ind+st.bold.Render(k)+":")
				walk(st, out, ind+"  ", c, width)
			case []any:
				*out = append(*out, ind+st.bold.Render(k)+":")
				walk(st, out, ind+"  ", c, width)
			default:
				*out = append(*out, ind+st.bold.Render(k)+": "+scalar(c))
			}
		}
	case []any:
		if len(t) == 0 {
			*out = append(*out, ind+st.dim.Render("(empty)"))
			return
		}
		if hdr, rows, ok := flatTable(t); ok {
			tbl := renderTable(st, hdr, rows, width-len(ind), -1)
			for _, l := range strings.Split(tbl, "\n") {
				*out = append(*out, ind+strings.TrimPrefix(l, "  "))
			}
			return
		}
		for _, it := range t {
			switch c := it.(type) {
			case map[string]any, []any:
				*out = append(*out, ind+"-")
				walk(st, out, ind+"  ", c, width)
			default:
				*out = append(*out, ind+"- "+scalar(c))
			}
		}
	default:
		*out = append(*out, ind+scalar(t))
	}
}

// flatTable reports whether every element is an object with only scalar
// values, returning headers (name-ish keys first) and rows.
func flatTable(items []any) ([]string, [][]string, bool) {
	keySet := map[string]bool{}
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			return nil, nil, false
		}
		for k, v := range m {
			switch v.(type) {
			case map[string]any, []any:
				return nil, nil, false
			}
			keySet[k] = true
		}
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		ri, rj := keyRank(keys[i]), keyRank(keys[j])
		if ri != rj {
			return ri < rj
		}
		return keys[i] < keys[j]
	})
	if len(keys) > 8 {
		return nil, nil, false
	}
	rows := make([][]string, len(items))
	for i, it := range items {
		m := it.(map[string]any)
		row := make([]string, len(keys))
		for j, k := range keys {
			if v, ok := m[k]; ok {
				row[j] = scalar(v)
			} else {
				row[j] = "-"
			}
		}
		rows[i] = row
	}
	hdr := make([]string, len(keys))
	for i, k := range keys {
		hdr[i] = strings.ToUpper(k)
	}
	return hdr, rows, true
}

func keyRank(k string) int {
	switch k {
	case "name":
		return 0
	case "type":
		return 1
	}
	return 2
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func scalar(v any) string {
	switch t := v.(type) {
	case nil:
		return "-"
	case string:
		if t == "" {
			return "-"
		}
		return t
	case bool:
		return yesNo(t)
	case json.Number:
		return t.String()
	}
	return fmt.Sprint(v)
}
