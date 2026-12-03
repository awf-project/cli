//go:build !windows

package agents

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecCLIExecutor_RunWithEnvRunsInWorkingDir(t *testing.T) {
	dir := t.TempDir()
	pwd, err := exec.LookPath("pwd")
	if err != nil {
		t.Skip("pwd is not available")
	}

	var out bytes.Buffer
	if _, _, err := NewExecCLIExecutor().RunWithEnv(context.Background(), pwd, dir, nil, &out, nil); err != nil {
		t.Fatalf("run in %s: %v", dir, err)
	}

	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("resolve %s: %v", dir, err)
	}
	got, err := filepath.EvalSymlinks(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatalf("resolve printed directory %q: %v", out.String(), err)
	}
	if got != want {
		t.Fatalf("ran in %q, want %q", got, want)
	}
}

func TestExecCLIExecutor_RunWithEnvRefusesAMissingWorkingDir(t *testing.T) {
	pwd, err := exec.LookPath("pwd")
	if err != nil {
		t.Skip("pwd is not available")
	}

	missing := filepath.Join(t.TempDir(), "absent")
	if _, _, err := NewExecCLIExecutor().RunWithEnv(context.Background(), pwd, missing, nil, nil, nil); err == nil {
		t.Fatalf("expected an error for the missing working directory %s", missing)
	}
}
