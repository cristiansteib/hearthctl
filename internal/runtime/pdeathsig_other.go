//go:build !linux

package runtime

import "os/exec"

func setParentDeathSignal(*exec.Cmd) {}
