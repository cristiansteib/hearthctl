package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// CheckOutput is the JSON shape of `check <controller>`.
type CheckOutput struct {
	OK     bool                     `json:"ok"`
	DryRun bool                     `json:"dryRun"`
	Via    string                   `json:"via"` // daemon | in-process
	Error  string                   `json:"error,omitempty"`
	Status runtime.ControllerStatus `json:"status"`
}

func renderCheck(w io.Writer, out CheckOutput) {
	st := out.Status
	name := st.Name
	if name == "" {
		name = "controller"
	}
	fmt.Fprintf(w, "%s dry-run check: %s\n", name, map[bool]string{true: "OK", false: "FAILED"}[out.OK])
	if out.Error != "" {
		fmt.Fprintf(w, "error: %s\n", out.Error)
	}
	fmt.Fprintln(w)
	kv(w, "Phase", string(st.Phase), "Last error", dash(st.LastError))
	rows := [][]string{}
	for _, c := range st.Conditions {
		rows = append(rows, []string{c.Type, string(c.Status), dash(c.Reason), dash(c.Message)})
	}
	fmt.Fprintln(w)
	table(w, []string{"CONDITION", "STATUS", "REASON", "MESSAGE"}, rows)
	if len(st.Details) > 0 {
		fmt.Fprintf(w, "\nDetails:\n%s\n", string(st.Details))
	}
}

// checkController runs one dry-run reconcile of name: in the daemon on a
// throwaway instance when reachable, else in-process. code is the exit code
// to use when out.OK is false.
func (e *cliEnv) checkController(ctx context.Context, name string) (out CheckOutput, code int, err error) {
	var (
		st   runtime.ControllerStatus
		rerr error
		via  string
	)
	cl, err := e.reachableDaemon(ctx)
	if err != nil {
		return out, 0, err
	}
	if cl != nil {
		// Runs inside the daemon (which can read the credentials) on a
		// throwaway instance; the live controller is untouched.
		via = viaDaemon
		cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		if st, err = cl.CheckController(cctx, name); err != nil {
			return out, 0, err
		}
		if st.LastError != "" {
			rerr = errors.New(st.LastError)
		}
	} else {
		via = viaInProcess
		if st, rerr, err = e.checkInProcess(ctx, name); err != nil {
			return out, 0, err
		}
	}
	out = CheckOutput{OK: rerr == nil, DryRun: true, Via: via, Status: st}
	code = ExitNotReady
	if rerr != nil {
		out.Error = rerr.Error()
		if errors.Is(rerr, context.DeadlineExceeded) {
			code = ExitTimeout
		}
	} else if st.Phase == runtime.PhaseFailed || st.Phase == runtime.PhaseDegraded {
		out.OK = false
	}
	return out, code, nil
}

// checkInProcess builds the controller in this process (dry-run) and runs
// one reconcile. It needs read access to the credentials, so it is the
// fallback for root / dev mode when no daemon is reachable.
func (e *cliEnv) checkInProcess(ctx context.Context, name string) (runtime.ControllerStatus, error, error) {
	cfg, err := e.loadConfig()
	if err != nil {
		return runtime.ControllerStatus{}, nil, err
	}
	cc := cfg.Controller(name)
	reg, ok := runtime.Registered()[name]
	if !ok {
		return runtime.ControllerStatus{}, nil, newErr(api.CodeNotFound, "available controllers: "+strings.Join(registeredNames(), ", "), "unknown controller %q", name)
	}
	level, err := parseLogLevel(e.logLevel)
	if err != nil {
		return runtime.ControllerStatus{}, nil, err
	}
	log := slog.New(slog.NewTextHandler(e.err, &slog.HandlerOptions{Level: level}))
	stateDir, err := os.MkdirTemp("", "hearthctl-check-*")
	if err != nil {
		return runtime.ControllerStatus{}, nil, err
	}
	defer os.RemoveAll(stateDir)

	status := runtime.NewMemoryStatus(name, reg.Description)
	ctl := reg.Factory(runtime.Deps{Log: log.With("controller", name), Status: status, Secrets: e.store(), StateDir: stateDir, DryRun: true})
	if err := ctl.Configure(func(v any) error { return config.DecodeSpec(cc, v) }); err != nil {
		return runtime.ControllerStatus{}, nil, newErr(api.CodeInvalidArgument, "fix it with `hearthctl edit controller "+name+"` or `hearthctl get controller "+name+" -o yaml`", "invalid %s spec: %v", name, err)
	}
	rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, rerr := ctl.Reconcile(rctx, runtime.Request{Key: runtime.DefaultKey, Reason: "check"})

	st := status.Snapshot()
	st.DryRun, st.Enabled = true, cc.Enabled
	return st, rerr, nil
}
