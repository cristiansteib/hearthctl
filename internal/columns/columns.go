// Package columns renders table columns the way Kubernetes renders a CRD's
// additionalPrinterColumns: each column reads the object's JSON form (what
// `get -o json` prints) through a JSONPath or a CEL expression, and its type
// and format decide how the value is printed. Kinds declare their columns
// with it, and users add their own in the config file.
package columns

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Column types (as in apiextensions.k8s.io printer columns).
const (
	TypeString  = "string"
	TypeInteger = "integer"
	TypeNumber  = "number"
	TypeBoolean = "boolean"
	TypeDate    = "date" // printed as an age: 3m, 2h, 5d
)

// Formats for integer and number columns.
const (
	FormatBytes   = "bytes"   // 12Mi
	FormatPercent = "percent" // 3.1%
)

// Health classes a column's health expression may return.
const (
	HealthOK   = "ok"   // ready, in sync
	HealthInfo = "info" // in progress, unknown
	HealthWarn = "warn" // degraded, pending
	HealthBad  = "bad"  // failed
)

// Column is one printer column. Exactly one of JSONPath and Expression is
// set. Priority 0 columns are always shown; higher numbers are dropped first
// when the terminal is narrow (`get -o wide` shows all).
type Column struct {
	Name        string `yaml:"name" json:"name"`
	Type        string `yaml:"type,omitempty" json:"type,omitempty"`
	Format      string `yaml:"format,omitempty" json:"format,omitempty"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Priority    int    `yaml:"priority,omitempty" json:"priority,omitempty"`
	// JSONPath selects the value, kubectl style: .status.phase,
	// .status.conditions[?(@.type=="Ready")].message, .spec.items[*].name.
	JSONPath string `yaml:"jsonPath,omitempty" json:"jsonPath,omitempty"`
	// Expression is CEL over self (the object). Besides the standard
	// library it has quantity(n) (12Mi), percent(n) (3.1%) and age(t) (5m).
	Expression string `yaml:"expression,omitempty" json:"expression,omitempty"`
	// Health is CEL over self and value (the printed cell) returning
	// "ok", "info", "warn", "bad" or "": the cell's and row's colour.
	Health   string `yaml:"health,omitempty" json:"health,omitempty"`
	MinWidth int    `yaml:"minWidth,omitempty" json:"minWidth,omitempty"`
}

// Validate checks the column's fields and compiles its expressions.
func (c Column) Validate() error {
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("name is required")
	}
	switch {
	case c.JSONPath == "" && c.Expression == "":
		return fmt.Errorf("column %q: set jsonPath or expression", c.Name)
	case c.JSONPath != "" && c.Expression != "":
		return fmt.Errorf("column %q: set only one of jsonPath and expression", c.Name)
	}
	switch c.Type {
	case "", TypeString, TypeInteger, TypeNumber, TypeBoolean, TypeDate:
	default:
		return fmt.Errorf("column %q: type must be string|integer|number|boolean|date, got %q", c.Name, c.Type)
	}
	switch c.Format {
	case "":
	case FormatBytes, FormatPercent:
		if c.Type != TypeInteger && c.Type != TypeNumber {
			return fmt.Errorf("column %q: format %s needs type integer or number", c.Name, c.Format)
		}
	default:
		return fmt.Errorf("column %q: format must be bytes|percent, got %q", c.Name, c.Format)
	}
	if c.Priority < 0 {
		return fmt.Errorf("column %q: priority must not be negative", c.Name)
	}
	if c.JSONPath != "" {
		if _, err := parsePath(c.JSONPath); err != nil {
			return fmt.Errorf("column %q: jsonPath: %w", c.Name, err)
		}
	}
	if c.Expression != "" {
		if _, err := program(c.Expression, false); err != nil {
			return fmt.Errorf("column %q: expression: %w", c.Name, err)
		}
	}
	if c.Health != "" {
		if _, err := program(c.Health, true); err != nil {
			return fmt.Errorf("column %q: health: %w", c.Name, err)
		}
	}
	return nil
}

// ValidateAll validates every column and rejects duplicate names.
func ValidateAll(cols []Column) error {
	seen := map[string]bool{}
	for _, c := range cols {
		if err := c.Validate(); err != nil {
			return err
		}
		k := strings.ToLower(c.Name)
		if seen[k] {
			return fmt.Errorf("duplicate column %q", c.Name)
		}
		seen[k] = true
	}
	return nil
}

// Cell is one rendered cell: its text ("" when the value is missing) and
// health class.
type Cell struct {
	Text   string
	Health string
}

// Render evaluates cols against obj, the object's JSON form (see Document).
// A value that is missing or fails to evaluate renders as "".
func Render(cols []Column, obj any) []Cell {
	out := make([]Cell, len(cols))
	for i, c := range cols {
		out[i] = c.render(obj)
	}
	return out
}

func (c Column) render(obj any) Cell {
	var v any
	var ok bool
	if c.JSONPath != "" {
		v, ok = lookupPath(c.JSONPath, obj)
	} else {
		v, ok = evalExpr(c.Expression, obj, false, "")
	}
	cell := Cell{}
	if ok {
		cell.Text = strings.ReplaceAll(c.format(v), "\n", " ")
	}
	if c.Health != "" {
		if h, ok := evalExpr(c.Health, obj, true, cell.Text); ok {
			if s, _ := h.(string); s == HealthOK || s == HealthInfo || s == HealthWarn || s == HealthBad {
				cell.Health = s
			}
		}
	}
	return cell
}

// Document converts v (an object with json tags) to its JSON form: maps,
// slices, strings, bools, int64 for whole numbers and float64 otherwise.
func Document(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.UseNumber()
	var out any
	if err := d.Decode(&out); err != nil {
		return nil, err
	}
	return numbers(out), nil
}

func numbers(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = numbers(x)
		}
	case []any:
		for i, x := range t {
			t[i] = numbers(x)
		}
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i
		}
		f, _ := t.Float64()
		return f
	}
	return v
}

// format prints v according to the column's type and format.
func (c Column) format(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case []any:
		parts := make([]string, 0, len(t))
		for _, x := range t {
			if s := c.format(x); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ",")
	}
	switch c.Type {
	case TypeDate:
		return Age(v)
	case TypeInteger, TypeNumber:
		f, ok := toFloat(v)
		if !ok {
			return fmt.Sprint(v)
		}
		switch c.Format {
		case FormatBytes:
			return Quantity(f)
		case FormatPercent:
			return Percent(f)
		}
		if c.Type == TypeInteger {
			return strconv.FormatInt(int64(math.Round(f)), 10)
		}
	}
	return scalar(v)
}

func scalar(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case uint64:
		return strconv.FormatUint(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case time.Time:
		return t.UTC().Format(time.RFC3339)
	case time.Duration:
		return t.String()
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case int64:
		return float64(t), true
	case uint64:
		return float64(t), true
	case float64:
		return t, true
	case int:
		return float64(t), true
	case string:
		f, err := strconv.ParseFloat(t, 64)
		return f, err == nil
	}
	return 0, false
}

// Percent formats a CPU share of one core: 0.4%, 12%.
func Percent(p float64) string {
	if p < 10 {
		return fmt.Sprintf("%.1f%%", p)
	}
	return fmt.Sprintf("%.0f%%", p)
}

// Quantity formats a size in binary units, kubectl style: 512, 9.8Mi, 12Mi.
func Quantity(n float64) string {
	const k = 1024
	units := []string{"", "Ki", "Mi", "Gi", "Ti"}
	v, i := n, 0
	for v >= k && i < len(units)-1 {
		v /= k
		i++
	}
	if v < 10 && i > 0 {
		return fmt.Sprintf("%.1f%s", v, units[i])
	}
	return fmt.Sprintf("%.0f%s", v, units[i])
}

// now is the clock ages are measured against (a seam for tests).
var now = time.Now

// Age renders how long ago a time was (3s, 5m, 2h, 7d): t is a time.Time or
// an RFC 3339 string. "" when it is not a time.
func Age(t any) string {
	var at time.Time
	switch v := t.(type) {
	case time.Time:
		at = v
	case *time.Time:
		if v == nil {
			return ""
		}
		at = *v
	case string:
		p, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return ""
		}
		at = p
	default:
		return ""
	}
	if at.IsZero() {
		return ""
	}
	d := now().Sub(at)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}
