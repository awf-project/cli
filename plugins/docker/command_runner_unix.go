//go:build unix

package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func configureComposeCancellation(command *exec.Cmd, attachedUp bool) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	signal := syscall.SIGKILL
	if attachedUp {
		// Compose handles TERM by stopping its services. Allow its default
		// 10-second container stop window before exec forces termination.
		signal = syscall.SIGTERM
		command.WaitDelay = 15 * time.Second
	}
	command.Cancel = func() error {
		err := syscall.Kill(-command.Process.Pid, signal)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		if err != nil {
			return fmt.Errorf("signal docker compose process group: %w", err)
		}
		return nil
	}
}
