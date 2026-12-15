package cli

// The test binary links every controller, like cmd/hearthctl does.
import (
	"encoding/json"
	"testing"

	"github.com/cristiansteib/hearthctl/internal/columns"
	_ "github.com/cristiansteib/hearthctl/internal/controllers/bot"
	_ "github.com/cristiansteib/hearthctl/internal/controllers/node"
	"github.com/cristiansteib/hearthctl/internal/resources"
)

// Every kind's columns compile and render, with and without a status (the
// kinds of the controller packages are only linked here).
func TestAllKindsColumns(t *testing.T) {
	for _, k := range resources.RegisteredKinds() {
		if err := columns.ValidateAll(k.Columns); err != nil {
			t.Errorf("%s: %v", k.Name, err)
		}
		var status any
		_ = json.Unmarshal([]byte(`{"phase":"Ready","ready":true,"problems":["DiskPressure"],"load":[0.5,0.4,0.3],
			"memory":{"usedPercent":41.5},"filesystems":[{"mountPoint":"/","usedPercent":63}],"temperatureCelsius":51.2,
			"lastRun":{"bytes":1234,"error":""},"snapshots":3,"sent":2,"nextRun":"2026-12-16T03:30:00Z"}`), &status)
		for _, st := range []any{nil, status} {
			o := resources.Object{APIVersion: resources.APIVersion, Kind: k.Name, Metadata: resources.Metadata{Name: "x"}, Status: st}
			for i, c := range resources.Cells(k.Columns, o) {
				if c.Text == "<error>" {
					t.Errorf("%s column %s: error cell", k.Name, k.Columns[i].Name)
				}
			}
		}
	}
}
