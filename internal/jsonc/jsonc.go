// Package jsonc reads and writes hearthctl's state files: JSON with comments
// (`//` line and `/* */` block comments) and trailing commas, so a human can
// read, annotate or hand-fix them. Files written by Marshal start with a short
// `//` header saying what the file is and that hearthctl rewrites it.
//
// Write the result atomically with internal/safefs (temp file, fsync, rename,
// directory fsync); never write a state file another way.
package jsonc

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// ErrUnterminatedComment is returned by Strip for a `/*` without `*/`.
var ErrUnterminatedComment = errors.New("jsonc: unterminated block comment")

// Strip returns data as plain JSON: comments are replaced by spaces (newlines
// are kept, so json error offsets still point at the right line), a trailing
// comma before `}` or `]` is replaced by a space, and a leading UTF-8 BOM is
// dropped. Strings, including escaped quotes and comment-like text inside
// them, are left untouched. The input is not validated beyond that; the JSON
// decoder reports any remaining syntax error.
func Strip(data []byte) ([]byte, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	out := make([]byte, 0, len(data))
	comma := -1   // index in out of a comma not yet followed by a value
	var last byte // last significant (non-space, non-comment) byte
	for i := 0; i < len(data); i++ {
		c := data[i]
		switch {
		case c == '"':
			comma = -1
			j := i + 1
			for j < len(data) && data[j] != '"' {
				if data[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(data) {
				return append(out, data[i:]...), nil // unterminated: the decoder reports it
			}
			out = append(out, data[i:j+1]...)
			i = j
			last = '"'
		case c == '/' && i+1 < len(data) && data[i+1] == '/':
			for i < len(data) && data[i] != '\n' {
				out = append(out, ' ')
				i++
			}
			if i < len(data) {
				out = append(out, '\n')
			}
		case c == '/' && i+1 < len(data) && data[i+1] == '*':
			end := bytes.Index(data[i+2:], []byte("*/"))
			if end < 0 {
				return nil, ErrUnterminatedComment
			}
			for _, b := range data[i : i+2+end+2] {
				if b == '\n' {
					out = append(out, '\n')
				} else {
					out = append(out, ' ')
				}
			}
			i += 2 + end + 1
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			out = append(out, c)
		case c == ',':
			comma = -1
			if last != 0 && last != '{' && last != '[' && last != ',' && last != ':' {
				comma = len(out) // follows a value: may be trailing
			}
			out = append(out, c)
			last = c
		case c == '}' || c == ']':
			if comma >= 0 {
				out[comma] = ' '
			}
			comma = -1
			out = append(out, c)
			last = c
		default:
			comma = -1
			out = append(out, c)
			last = c
		}
	}
	return out, nil
}

// Unmarshal strips comments and trailing commas, then decodes like
// encoding/json.
func Unmarshal(data []byte, v any) error {
	b, err := Strip(data)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// Marshal encodes v as indented JSON (two spaces) ending in a newline,
// preceded by header as `// ` comment lines (an empty header adds none).
func Marshal(v any, header string) ([]byte, error) {
	body, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if header = strings.TrimRight(header, "\n"); header != "" {
		for _, l := range strings.Split(header, "\n") {
			l = strings.TrimRight(l, "\r")
			if l == "" {
				b.WriteString("//\n")
				continue
			}
			b.WriteString("// " + l + "\n")
		}
	}
	b.Write(body)
	b.WriteByte('\n')
	return b.Bytes(), nil
}
