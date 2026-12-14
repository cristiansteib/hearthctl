package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/safefs"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Process exit codes (stable; documented in `hearthctl schema`).
const (
	ExitOK          = 0
	ExitInternal    = 1
	ExitUsage       = 2
	ExitNotFound    = 3
	ExitUnavailable = 4
	ExitPermission  = 5
	ExitTimeout     = 6
	ExitNotReady    = 7
	ExitConflict    = 8
)

// CodeNotReady is the error code for "controller(s) not Ready" (exit 7).
const CodeNotReady = api.CodeNotReady

// CodeConflict is the error code for "resource changed since it was read"
// (stale metadata.resourceVersion; exit 8). Defined here because
// internal/api/types.go is a frozen contract; the resource store runs in the
// CLI, so it never crosses the daemon API.
const CodeConflict = "conflict"

const sudoHint = "re-run with sudo, or set HEARTHCTL_CONFIG / HEARTHCTL_SECRETS_DIR for unprivileged dev use"

// exitError carries an exit code for a case where the command already printed
// its own output (e.g. `status --check`); nothing more is printed.
type exitError struct{ code int }

func (e *exitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

func newErr(code, hint, format string, a ...any) *api.Error {
	return &api.Error{Code: code, Message: fmt.Sprintf(format, a...), Hint: hint}
}

func usageErr(err error) *api.Error {
	return &api.Error{
		Code:    api.CodeInvalidArgument,
		Message: err.Error(),
		Hint:    "run `hearthctl <command> --help`, or `hearthctl schema` for the full command tree",
	}
}

// exitCodeForCode maps a stable error code to a process exit code.
func exitCodeForCode(code string) int {
	switch code {
	case api.CodeInvalidArgument:
		return ExitUsage
	case api.CodeNotFound:
		return ExitNotFound
	case api.CodeUnavailable:
		return ExitUnavailable
	case api.CodePermissionDenied:
		return ExitPermission
	case api.CodeTimeout:
		return ExitTimeout
	case CodeNotReady:
		return ExitNotReady
	case CodeConflict:
		return ExitConflict
	default:
		return ExitInternal
	}
}

// ErrorCodes lists every stable error code, in exit-code order.
func ErrorCodes() []string {
	return []string{
		api.CodeInternal, api.CodeInvalidArgument, api.CodeNotFound, api.CodeUnavailable,
		api.CodePermissionDenied, api.CodeTimeout, CodeNotReady, CodeConflict,
	}
}

// normalize converts any error into either *api.Error or *exitError.
// unsafeHint goes with safefs.ErrUnsafe: root found a symlink or an
// unexpected file where only hearthctl's own files belong, and refused to
// work through it.
const unsafeHint = "a symlink or unexpected file was found where hearthctl expected its own file or directory; nothing was changed through it. " +
	"Inspect it (it may have been planted by a member of the hearthctl group or by the daemon user), remove it, and re-run"

func normalize(err error) error {
	if err == nil {
		return nil
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return ee
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return newErr(api.CodeTimeout, "retry, or raise the timeout flag if the command has one", "%v", err)
	case errors.Is(err, context.Canceled):
		return newErr(api.CodeInternal, "", "interrupted")
	case errors.Is(err, safefs.ErrUnsafe):
		return newErr(api.CodePermissionDenied, unsafeHint, "%v", err)
	case errors.Is(err, fs.ErrPermission):
		return newErr(api.CodePermissionDenied, sudoHint, "%v", err)
	case errors.Is(err, secrets.ErrNoDataKey):
		return newErr(api.CodeUnavailable, "sudo hearthctl install", "%v", err)
	case errors.Is(err, secrets.ErrWrongKey), errors.Is(err, secrets.ErrCorrupt):
		return newErr(api.CodeInternal, "store the credential again with `hearthctl auth cloudflare`", "%v", err)
	case errors.Is(err, secrets.ErrNotFound):
		return newErr(api.CodeNotFound, "run `hearthctl auth status`", "%v", err)
	case errors.Is(err, runtime.ErrUnknownController):
		return newErr(api.CodeNotFound, "run `hearthctl get controllers`", "%v", err)
	case errors.Is(err, runtime.ErrControllerDisabled):
		return newErr(api.CodeInvalidArgument, "enable it first: `hearthctl enable <name>`", "%v", err)
	}
	return newErr(api.CodeInternal, "", "%v", err)
}

// exitCode returns the process exit code for a normalized error.
func exitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		return exitCodeForCode(ae.Code)
	}
	return ExitInternal
}
