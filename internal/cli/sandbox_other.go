//go:build !linux

package cli

import (
	"errors"
	execpkg "os/exec"
	"syscall"
)

func startSandboxed(cmd *execpkg.Cmd) error { return cmd.Start() }

const (
	sandboxHideFlag = "sandbox-hide"
	sandboxedFlag   = "sandboxed"
)

func sandboxAttr() *syscall.SysProcAttr { return nil }

func enterSandbox([]string) error { return errors.New("controller isolation needs Linux") }

func checkSandboxed([]string) error { return nil }
