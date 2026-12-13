package cli

import (
	"fmt"
	"io"
	goruntime "runtime"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/update"
)

// VersionOutput is the JSON shape of `hearthctl version`. self-update runs
// `<new binary> version --json` and checks version/goos/goarch.
type VersionOutput struct {
	Version   string `json:"version"`
	GoVersion string `json:"goVersion"`
	GOOS      string `json:"goos"`
	GOARCH    string `json:"goarch"`
	GOARM     string `json:"goarm"` // "" unless goarch is arm
	Asset     string `json:"asset"` // release asset arch: amd64, arm64, armv7, armv6
	DevBuild  bool   `json:"devBuild"`
}

func newVersionCmd(e *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print the hearthctl version",
		Args:  cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			v := VersionOutput{
				Version: e.version, GoVersion: goruntime.Version(),
				GOOS: goruntime.GOOS, GOARCH: goruntime.GOARCH, GOARM: update.GOARM(),
				Asset: update.AssetArch(), DevBuild: update.IsDevBuild(e.version),
			}
			return e.p().emit(v, func(w io.Writer) {
				fmt.Fprintf(w, "hearthctl %s (%s, %s/%s)\n", v.Version, v.GoVersion, v.GOOS, v.Asset)
			})
		}),
	}
	return annotate(cmd, "no", false, "VersionOutput")
}
