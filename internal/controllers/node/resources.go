package node

import (
	"context"
	"encoding/json"

	"github.com/cristiansteib/hearthctl/internal/columns"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/resources"
)

// KindNode is the read-only Node kind: this host, as the node controller
// last observed it.
const KindNode = "Node"

func init() {
	resources.RegisterKind(resources.Kind{
		Name: KindNode, Plural: "nodes", ShortNames: []string{"no"}, ReadOnly: true,
		Description: "This host's health as the node controller sees it (enable it with `hearthctl enable node`)",
		Columns: []resources.Column{
			{Name: "Name", MinWidth: 12, JSONPath: ".metadata.name"},
			{Name: "Status", MinWidth: 9,
				Expression: `!has(self.status) ? "Unknown" : has(self.status.problems) ? self.status.problems.join(",") : "Ready"`,
				Health:     `value == "Ready" ? "ok" : value == "Unknown" ? "info" : "warn"`},
			{Name: "Load", Priority: 1, MinWidth: 4, Type: columns.TypeNumber, Description: "1-minute load average",
				JSONPath: ".status.load[0]"},
			{Name: "Memory", Priority: 1, MinWidth: 6, Type: columns.TypeNumber, Format: columns.FormatPercent,
				Description: "Memory in use (not available)", JSONPath: ".status.memory.usedPercent"},
			{Name: "Root", Priority: 1, MinWidth: 5, Type: columns.TypeNumber, Format: columns.FormatPercent,
				Description: "Root filesystem in use", JSONPath: `.status.filesystems[?(@.mountPoint=="/")].usedPercent`},
			{Name: "Temp", Priority: 1, MinWidth: 5, Description: "Hottest thermal zone",
				Expression: `has(self.status.temperatureCelsius) ? string(int(self.status.temperatureCelsius)) + "°C" : ""`},
			{Name: "Up", Priority: 2, MinWidth: 4, Type: columns.TypeDate, Description: "Time since boot",
				JSONPath: ".status.bootTime"},
			{Name: "OS", Priority: 3, MinWidth: 12, JSONPath: ".status.os"},
			{Name: "Model", Priority: 4, MinWidth: 12, JSONPath: ".status.model"},
			{Name: "Kernel", Priority: 4, MinWidth: 8, JSONPath: ".status.kernel"},
		},
	}, nodeHandler{})
}

type nodeHandler struct{}

func (nodeHandler) Owner() string { return Name }

func (nodeHandler) List(ctx context.Context, env *resources.Env) ([]resources.Object, error) {
	st, ok := env.ControllerStatus(ctx, Name)
	if !ok || !st.Enabled || len(st.Details) == 0 {
		return []resources.Object{}, nil
	}
	var d Details
	if err := json.Unmarshal(st.Details, &d); err != nil || d.Hostname == "" {
		return []resources.Object{}, nil
	}
	return []resources.Object{{
		APIVersion: resources.APIVersion, Kind: KindNode,
		Metadata: resources.Metadata{Name: d.Hostname, Owner: Name},
		Status:   d,
	}}, nil
}

func (nodeHandler) Apply(context.Context, *resources.Env, *config.Doc, resources.Object) (resources.ApplyResult, error) {
	return resources.ApplyResult{}, resources.ErrReadOnly
}

func (nodeHandler) Delete(context.Context, *resources.Env, *config.Doc, string) (resources.ApplyResult, error) {
	return resources.ApplyResult{}, resources.ErrReadOnly
}
