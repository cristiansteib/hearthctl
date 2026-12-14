package columns

import (
	"testing"
	"time"
)

type proc struct {
	CPU      float64 `json:"cpuPercent"`
	CPUPeak  float64 `json:"cpuPeakPercent"`
	Mem      uint64  `json:"memoryBytes"`
	MemPeak  uint64  `json:"memoryPeakBytes"`
	Restarts int     `json:"restarts"`
	Started  string  `json:"startedAt"`
}

type cond struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type obj struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Enabled bool              `json:"enabled"`
		Labels  map[string]string `json:"labels,omitempty"`
	} `json:"spec"`
	Status *struct {
		Phase      string `json:"phase"`
		Conditions []cond `json:"conditions"`
		Process    *proc  `json:"process,omitempty"`
	} `json:"status,omitempty"`
}

func doc(t *testing.T, withStatus bool) any {
	t.Helper()
	var o obj
	o.Metadata.Name = "ddns"
	o.Spec.Enabled = true
	o.Spec.Labels = map[string]string{"a.b": "x"}
	if withStatus {
		o.Status = &struct {
			Phase      string `json:"phase"`
			Conditions []cond `json:"conditions"`
			Process    *proc  `json:"process,omitempty"`
		}{
			Phase: "Ready",
			Conditions: []cond{
				{Type: "Ready", Status: "True", Message: "all in sync"},
				{Type: "Synced", Status: "False", Message: "pending"},
			},
			Process: &proc{CPU: 0.4, CPUPeak: 3.1, Mem: 10276044, MemPeak: 12 << 20, Restarts: 2,
				Started: now().Add(-5 * time.Minute).UTC().Format(time.RFC3339)},
		}
	}
	d, err := Document(o)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRender(t *testing.T) {
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = time.Now })

	cols := []Column{
		{Name: "Name", JSONPath: ".metadata.name"},
		{Name: "Phase", JSONPath: "{.status.phase}", Health: `value == "Ready" ? "ok" : "warn"`},
		{Name: "Ready", JSONPath: `.status.conditions[?(@.type=="Ready")].message`},
		{Name: "Not ready", JSONPath: `.status.conditions[?(@.status!="True")].type`},
		{Name: "Types", JSONPath: `.status.conditions[*].type`},
		{Name: "Last", JSONPath: `.status.conditions[-1].status`},
		{Name: "Label", JSONPath: `.spec.labels['a.b']`},
		{Name: "Enabled", Type: TypeBoolean, JSONPath: ".spec.enabled"},
		{Name: "Mem", Type: TypeInteger, Format: FormatBytes, JSONPath: ".status.process.memoryBytes"},
		{Name: "CPU", Type: TypeNumber, Format: FormatPercent, JSONPath: ".status.process.cpuPercent"},
		{Name: "Started", Type: TypeDate, JSONPath: ".status.process.startedAt"},
		{Name: "CPU now/peak", Expression: `percent(self.status.process.cpuPercent) + " ↑" + percent(self.status.process.cpuPeakPercent)`},
		{Name: "Mem now/peak", Expression: `quantity(self.status.process.memoryBytes) + " ↑" + quantity(self.status.process.memoryPeakBytes)`},
		{Name: "Restarts", Expression: `self.status.process.restarts > 0 ? string(self.status.process.restarts) + " (" + age(self.status.process.startedAt) + " ago)" : "0"`,
			Health: `value.startsWith("0") ? "" : "warn"`},
		{Name: "Conds", Expression: `self.status.conditions.map(c, c.type)`},
		{Name: "Failing", Expression: `self.status.conditions.exists(c, c.status == "False")`},
		{Name: "Missing", JSONPath: ".status.nope"},
	}
	if err := ValidateAll(cols); err != nil {
		t.Fatal(err)
	}
	got := Render(cols, doc(t, true))
	want := []Cell{
		{Text: "ddns"}, {Text: "Ready", Health: "ok"}, {Text: "all in sync"}, {Text: "Synced"},
		{Text: "Ready,Synced"}, {Text: "False"}, {Text: "x"}, {Text: "true"}, {Text: "9.8Mi"}, {Text: "0.4%"},
		{Text: "5m"}, {Text: "0.4% ↑3.1%"}, {Text: "9.8Mi ↑12Mi"}, {Text: "2 (5m ago)", Health: "warn"},
		{Text: "Ready,Synced"}, {Text: "true"}, {Text: ""},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s: got %+v, want %+v", cols[i].Name, got[i], want[i])
		}
	}

	// Without a status every status column is empty, never an error.
	for i, c := range Render(cols, doc(t, false)) {
		name := cols[i].Name
		if name == "Name" || name == "Enabled" || name == "Label" {
			continue
		}
		if c.Text != "" {
			t.Errorf("%s without status: got %q", name, c.Text)
		}
	}
}

func TestValidate(t *testing.T) {
	bad := []Column{
		{Name: ""},
		{Name: "x"},
		{Name: "x", JSONPath: ".a", Expression: "1"},
		{Name: "x", JSONPath: "a.b"},
		{Name: "x", JSONPath: ".a[?(@.b)]"},
		{Name: "x", JSONPath: ".a[x]"},
		{Name: "x", Expression: "self.a +"},
		{Name: "x", Expression: "nope(self)"},
		{Name: "x", JSONPath: ".a", Health: "1"},
		{Name: "x", JSONPath: ".a", Type: "time"},
		{Name: "x", JSONPath: ".a", Format: "bytes"},
		{Name: "x", JSONPath: ".a", Priority: -1},
	}
	for _, c := range bad {
		if c.Validate() == nil {
			t.Errorf("%+v: want an error", c)
		}
	}
	if ValidateAll([]Column{{Name: "A", JSONPath: ".a"}, {Name: "a", JSONPath: ".b"}}) == nil {
		t.Error("duplicate names: want an error")
	}
}

func TestRunawayExpressionStops(t *testing.T) {
	c := Column{Name: "x", Expression: `[1,2,3,4,5,6,7,8,9,10].map(a, [1,2,3,4,5,6,7,8,9,10].map(b, [1,2,3,4,5,6,7,8,9,10].map(c, [1,2,3,4,5,6,7,8,9,10].map(d, [1,2,3,4,5,6,7,8,9,10].map(e, a+b+c+d+e)))))`}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := Render([]Column{c}, map[string]any{}); got[0].Text != "" {
		t.Errorf("over the cost limit: got %q, want empty", got[0].Text)
	}
}
