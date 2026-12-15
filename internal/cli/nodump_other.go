//go:build !linux

package cli

func noDump() error { return nil }
