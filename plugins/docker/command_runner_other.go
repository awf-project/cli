//go:build !unix

package main

import "os/exec"

// CommandContext already cancels the directly started process on these platforms.
func configureComposeCancellation(_ *exec.Cmd, _ bool) {}
