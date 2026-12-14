package jsonc

import (
	"encoding/json"
	"errors"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

func TestStripTable(t *testing.T) {
	cases := []struct {
		name, in string
		want     any
	}{
		{"plain", `{"a":1}`, map[string]any{"a": 1.0}},
		{"line comment", "// head\n{\"a\":1} // tail", map[string]any{"a": 1.0}},
		{"block comment", `{/* x */"a":/* y */1}`, map[string]any{"a": 1.0}},
		{"multiline block", "{\n/*\n * doc\n */\n\"a\": 1\n}", map[string]any{"a": 1.0}},
		{"comment in string", `{"u":"http://x/*y*/ // z"}`, map[string]any{"u": "http://x/*y*/ // z"}},
		{"escaped quote", `{"s":"a\"// not a comment\"b"}`, map[string]any{"s": `a"// not a comment"b`}},
		{"escaped backslash before quote", `{"s":"c:\\"} // c`, map[string]any{"s": `c:\`}},
		{"trailing comma object", `{"a":1,}`, map[string]any{"a": 1.0}},
		{"trailing comma array", `[1,2,]`, []any{1.0, 2.0}},
		{"trailing comma then comment", "{\"a\":[1, // one\n],\n// end\n}", map[string]any{"a": []any{1.0}}},
		{"comma inside string kept", `{"s":",]"}`, map[string]any{"s": ",]"}},
		{"crlf", "// h\r\n{\r\n  \"a\": 1, // c\r\n}\r\n", map[string]any{"a": 1.0}},
		{"nested", `{"a":{"b":[{"c":1,},],},}`, map[string]any{"a": map[string]any{"b": []any{map[string]any{"c": 1.0}}}}},
		{"bom", "\xef\xbb\xbf{\"a\":1}", map[string]any{"a": 1.0}},
		{"slash in value", `{"a":"/","b":"*"}`, map[string]any{"a": "/", "b": "*"}},
		{"unicode", `{"a":"ñ // ü"} /* ö */`, map[string]any{"a": "ñ // ü"}},
		{"comment without newline at eof", `[1] //x`, []any{1.0}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got any
			if err := Unmarshal([]byte(c.in), &got); err != nil {
				t.Fatalf("Unmarshal(%q): %v", c.in, err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("Unmarshal(%q) = %#v, want %#v", c.in, got, c.want)
			}
		})
	}
}

func TestStripKeepsLineNumbers(t *testing.T) {
	in := "// a\n/* b\nc */\n{\"x\": 1}"
	out, err := Strip([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(out), "\n") != strings.Count(in, "\n") || len(out) != len(in) {
		t.Fatalf("Strip changed layout: %q", out)
	}
}

func TestStripErrors(t *testing.T) {
	if _, err := Strip([]byte(`{"a":1 /* open`)); !errors.Is(err, ErrUnterminatedComment) {
		t.Fatalf("unterminated block: %v", err)
	}
	var v any
	if err := Unmarshal([]byte(`{"a":"open`), &v); err == nil {
		t.Fatal("unterminated string accepted")
	}
	if err := Unmarshal([]byte(`{"a":1,,}`), &v); err == nil {
		t.Fatal("double comma accepted")
	}
	if err := Unmarshal([]byte(`[,]`), &v); err == nil {
		t.Fatal("lone comma accepted")
	}
}

func TestMarshalRoundTrip(t *testing.T) {
	type doc struct {
		Version string   `json:"version"`
		List    []string `json:"list"`
		Note    string   `json:"note"`
	}
	in := doc{Version: "v1.2.3", List: []string{"a", "b"}, Note: "has // and /* */ inside"}
	b, err := Marshal(in, "hearthctl state.\nRewritten by hearthctl.\n\nThird line")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.HasPrefix(s, "// hearthctl state.\n// Rewritten by hearthctl.\n//\n// Third line\n{\n  \"version\"") || !strings.HasSuffix(s, "}\n") {
		t.Fatalf("layout:\n%s", s)
	}
	var out doc
	if err := Unmarshal(b, &out); err != nil || !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip: %+v %v", out, err)
	}
	if b, _ := Marshal(1, ""); string(b) != "1\n" {
		t.Fatalf("no header: %q", b)
	}
}

// TestStripRandomJSON: any valid JSON (with random comments and trailing
// commas sprinkled between tokens) strips back to the same value.
func TestStripRandomJSON(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	strs := []string{"", "//", "/*", "*/", `"`, `\`, ",]", "a,}", "x\ny", "\t", "ü"}
	var gen func(depth int) any
	gen = func(depth int) any {
		switch k := r.IntN(6); {
		case depth > 3 || k == 0:
			return strs[r.IntN(len(strs))]
		case k == 1:
			return float64(r.IntN(1000))
		case k == 2:
			return r.IntN(2) == 0
		case k == 3:
			a := []any{}
			for range r.IntN(4) {
				a = append(a, gen(depth+1))
			}
			return a
		default:
			m := map[string]any{}
			for range r.IntN(4) {
				m[strs[r.IntN(len(strs))]+"k"] = gen(depth + 1)
			}
			return m
		}
	}
	noise := func() string {
		switch r.IntN(4) {
		case 0:
			return " // c /* \" ,]\n"
		case 1:
			return "/* c // \" */"
		case 2:
			return "\r\n"
		}
		return ""
	}
	for i := range 300 {
		v := gen(0)
		b, _ := json.Marshal(v)
		// Insert noise after structural chars and a trailing comma before
		// every non-empty closing bracket, outside strings.
		var sb strings.Builder
		inStr, esc := false, false
		var prev rune
		for _, c := range string(b) {
			if !inStr && (c == '}' || c == ']') && prev != '{' && prev != '[' {
				sb.WriteString(",")
				sb.WriteString(noise())
			}
			sb.WriteRune(c)
			switch {
			case inStr && esc:
				esc = false
			case inStr && c == '\\':
				esc = true
			case c == '"':
				inStr = !inStr
			case !inStr && (c == '{' || c == '[' || c == ',' || c == ':'):
				sb.WriteString(noise())
			}
			prev = c
		}
		in := sb.String()
		var got any
		if err := Unmarshal([]byte(in), &got); err != nil {
			t.Fatalf("case %d: %v\n%s", i, err, in)
		}
		if !reflect.DeepEqual(got, v) {
			t.Fatalf("case %d:\n in  %s\n got %#v\nwant %#v", i, in, got, v)
		}
	}
}
