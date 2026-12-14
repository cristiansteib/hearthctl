package resources_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/columns"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/resources"
)

func cells(t *testing.T, k resources.Kind, o resources.Object) map[string]string {
	t.Helper()
	out := map[string]string{}
	for i, c := range resources.Cells(k.Columns, o) {
		out[k.Columns[i].Name] = c.Text
		if c.Health != "" {
			out[k.Columns[i].Name+"/health"] = c.Health
		}
	}
	return out
}

func TestBuiltinColumnsReadTheStatus(t *testing.T) {
	st, _ := newStore(t, baseConfig)
	ctl, _ := st.Kind("ctl")
	spec := func(enabled bool) string {
		if enabled {
			return "enabled: true\ndryRun: false\n"
		}
		return "enabled: false\ndryRun: false\n"
	}
	obj := func(enabled bool, status any) resources.Object {
		o := decode(t, "apiVersion: hearthctl/v1\nkind: Controller\nmetadata:\n  name: ddns\nspec:\n"+indent(spec(enabled)))[0]
		o.Status = status
		return o
	}
	started := time.Now().Add(-5 * time.Minute)
	running := &resources.ControllerStatus{Phase: "Degraded", LastError: "cloudflare: 403", ConsecutiveFailures: 2,
		Process: &resources.ProcessStatus{PID: 42, StartedAt: started, CPUPercent: 0.4, CPUPeakPercent: 3.1,
			MemoryBytes: 10276044, MemoryPeakBytes: 12 << 20, Restarts: 1}}
	got := cells(t, ctl, obj(true, running))
	for col, want := range map[string]string{
		"Status": "Degraded", "Status/health": "warn", "CPU": "0.4% ↑3.1%", "Memory": "9.8Mi ↑12Mi",
		"Restarts": "1 (5m ago)", "Restarts/health": "warn", "Failures": "2", "Failures/health": "warn",
		"Message": "cloudflare: 403", "Dry-run": "false",
	} {
		if got[col] != want {
			t.Errorf("%s: got %q, want %q", col, got[col], want)
		}
	}
	ready := &resources.ControllerStatus{Phase: "Ready", Conditions: []resources.Condition{{Type: "Ready", Status: "True", Message: "2 records in sync"}}}
	got = cells(t, ctl, obj(true, ready))
	if got["Status/health"] != "ok" || got["Message"] != "2 records in sync" || got["CPU"] != "" || got["Restarts"] != "" {
		t.Errorf("ready, no process: %v", got)
	}
	if got := cells(t, ctl, obj(true, nil)); got["Status"] != "Unknown" || got["Status/health"] != "info" {
		t.Errorf("daemon down: %v", got)
	}
	if got := cells(t, ctl, obj(false, nil)); got["Status"] != "Disabled" || got["Status/health"] != "" {
		t.Errorf("disabled: %v", got)
	}

	rec, _ := st.Kind("rec")
	r := decode(t, "apiVersion: hearthctl/v1\nkind: DNSRecord\nmetadata:\n  name: home.example.com\nspec:\n  zone: example.com\n  type: A\n")[0]
	for _, tc := range []struct {
		status       *resources.DNSRecordStatus
		want, health string
	}{
		{nil, "Unknown", ""},
		{&resources.DNSRecordStatus{InSync: true}, "InSync", "ok"},
		{&resources.DNSRecordStatus{Reason: "Pending"}, "Pending", "warn"},
		{&resources.DNSRecordStatus{LastError: "boom"}, "OutOfSync", "bad"},
	} {
		r.Status = nil
		if tc.status != nil {
			r.Status = tc.status
		}
		got := cells(t, rec, r)
		if got["Status"] != tc.want || got["Status/health"] != tc.health || got["Zone"] != "example.com" {
			t.Errorf("%+v: got %v", tc.status, got)
		}
	}
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n  ") + "\n"
}

func TestAdditionalPrinterColumns(t *testing.T) {
	cfg := baseConfig + `additionalPrinterColumns:
  ctl:
    - name: PID
      type: integer
      jsonPath: .status.process.pid
    - name: Status
      expression: 'has(self.status) ? self.status.phase.lowerAscii() : "?"'
  dnsrecords:
    - name: Proxied
      priority: 0
      type: boolean
      jsonPath: .spec.proxied
`
	st, p := newStore(t, cfg)
	ctl, _ := st.Kind("controllers")
	var names []string
	for _, c := range ctl.Columns {
		names = append(names, c.Name)
	}
	if strings.Join(names, ",") != "Name,Status,CPU,Memory,Restarts,Last success,Dry-run,Failures,Message,PID" {
		t.Fatalf("columns: %v", names)
	}
	o := decode(t, "apiVersion: hearthctl/v1\nkind: Controller\nmetadata:\n  name: ddns\nspec:\n  enabled: true\n")[0]
	o.Status = &resources.ControllerStatus{Phase: "Ready", Process: &resources.ProcessStatus{PID: 4242}}
	if got := cells(t, ctl, o); got["PID"] != "4242" || got["Status"] != "ready" {
		t.Errorf("got %v", got)
	}
	for _, k := range st.Kinds() {
		if k.Name == resources.KindDNSRecord && k.Columns[len(k.Columns)-1].Priority != 0 {
			t.Error("dnsrecords: Proxied should be replaced with priority 0")
		}
	}

	// The store picks up an edited file.
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(p, []byte(baseConfig), 0o660); err != nil {
		t.Fatal(err)
	}
	if ctl, _ := st.Kind("ctl"); ctl.Columns[len(ctl.Columns)-1].Name != "Message" {
		t.Error("columns from the old config are still there")
	}

	for name, bad := range map[string]string{
		"unknown kind": "additionalPrinterColumns:\n  pods:\n    - name: X\n      jsonPath: .a\n",
		"bad CEL":      "additionalPrinterColumns:\n  ctl:\n    - name: X\n      expression: 'self.'\n",
		"bad path":     "additionalPrinterColumns:\n  ctl:\n    - name: X\n      jsonPath: status\n",
		"no value":     "additionalPrinterColumns:\n  ctl:\n    - name: X\n",
	} {
		if err := os.WriteFile(p, []byte(baseConfig+bad), 0o660); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(p); err == nil || !strings.Contains(err.Error(), "additionalPrinterColumns") {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestRegisteredColumnsCompile(t *testing.T) {
	for _, k := range resources.RegisteredKinds() {
		if err := columns.ValidateAll(k.Columns); err != nil {
			t.Errorf("%s: %v", k.Name, err)
		}
	}
}
