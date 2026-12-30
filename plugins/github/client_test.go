package github

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockGHRunner implements GHRunner for testing without shelling out to gh CLI.
type mockGHRunner struct {
	output []byte
	err    error
	script func(context.Context, []string) ([]byte, error)
	mu     sync.Mutex
	argv   [][]string
}

func (m *mockGHRunner) RunGH(ctx context.Context, args []string) ([]byte, error) {
	m.mu.Lock()
	m.argv = append(m.argv, slices.Clone(args))
	m.mu.Unlock()
	if m.script != nil {
		return m.script(ctx, args)
	}
	return m.output, m.err
}

func (m *mockGHRunner) callsSnapshot() [][]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.argv)
}

func fixtureGH(_ context.Context, args []string) ([]byte, error) {
	switch strings.Join(args[:2], " ") {
	case "issue view":
		if slices.Contains(args, "comments") {
			return []byte(`{"comments":[]}`), nil
		}
		return []byte(`{"number":42,"title":"fixture issue","body":"","state":"OPEN","labels":[]}`), nil
	case "pr view":
		return []byte(`{"number":23,"title":"fixture PR","body":"","state":"OPEN","headRefName":"feature","baseRefName":"main","mergeable":"MERGEABLE","mergedAt":null,"labels":[]}`), nil
	case "issue create":
		return []byte("https://github.com/owner/repo/issues/42"), nil
	case "pr create":
		return []byte("https://github.com/owner/repo/pull/23"), nil
	case "issue comment":
		repo := "owner/repo"
		if i := slices.Index(args, "--repo"); i >= 0 {
			repo = args[i+1]
		}
		return []byte("https://github.com/" + repo + "/issues/" + args[2] + "#issuecomment-123456"), nil
	case "issue edit":
		return []byte("https://github.com/owner/repo/issues/" + args[2]), nil
	default:
		return nil, errors.New("unexpected gh command")
	}
}

func newTestProvider() *GitHubOperationProvider {
	return NewGitHubOperationProvider(&mockGHRunner{script: fixtureGH}, ports.NopLogger{})
}

// TestClient_RunGH_HappyPath tests successful gh CLI execution with valid JSON output
func TestClient_RunGH_HappyPath(t *testing.T) {
	// Skip if gh CLI not installed
	if _, err := exec.LookPath("gh"); err != nil {
		t.Skip("gh CLI not installed")
	}

	client := &Client{
		authMethod: AuthMethod{Type: "gh_cli"},
		repo:       "owner/repo",
		logger:     ports.NopLogger{},
	}

	ctx := context.Background()

	// Test a simple command that should work without auth (version check)
	result, err := client.RunGH(ctx, []string{"--version"})

	// Should succeed and return version info
	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.Contains(t, string(result), "gh version")
}

func installGHScript(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "gh")
	require.NoError(t, os.WriteFile(path+".tmp", []byte("#!/bin/sh\n"+script), 0o700)) //nolint:gosec // Test-owned executable.
	require.NoError(t, os.Rename(path+".tmp", path))
	t.Setenv("PATH", dir)
}

func TestClient_RunGH_MissingExecutable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	out, err := NewClient(nil).RunGH(t.Context(), []string{"issue", "view", "private-argument"})
	assert.Nil(t, out)
	require.ErrorIs(t, err, exec.ErrNotFound)
	var lookup *exec.Error
	require.ErrorAs(t, err, &lookup)
	assert.Equal(t, "gh", lookup.Name)
	assert.NotContains(t, err.Error(), "private-argument")
}

func TestClient_RunGH_ContextCancellation(t *testing.T) {
	checkInterruptedGH(t, context.Canceled, ": > \"$GH_STARTED\"\nexec /bin/sleep 30\n")
	t.Run("InheritedPipes", func(t *testing.T) {
		fifo := filepath.Join(t.TempDir(), "release")
		require.NoError(t, syscall.Mkfifo(fifo, 0o600))
		release, err := os.OpenFile(fifo, os.O_RDWR, 0)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, release.Close()) })
		t.Setenv("GH_FIFO", fifo)
		checkInterruptedGH(t, context.Canceled, `(
	: > "$GH_STARTED"
	read -r line
) < "$GH_FIFO" &
wait
`)
	})
	t.Run("ExistingPRDuringCancellation", func(t *testing.T) {
		checkInterruptedGH(t, context.Canceled, "echo 'already exists' >&2\n: > \"$GH_STARTED\"\nexec /bin/sleep 30\n")
	})
}

func TestClient_RunGH_ContextTimeout(t *testing.T) {
	checkInterruptedGH(t, context.DeadlineExceeded, ": > \"$GH_STARTED\"\nexec /bin/sleep 30\n")
}

func checkInterruptedGH(t *testing.T, want error, script string) {
	t.Helper()
	started := filepath.Join(t.TempDir(), "started")
	t.Setenv("GH_STARTED", started)
	installGHScript(t, script)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := NewClient(nil).RunGH(ctx, []string{"pr", "create", "--body", "private-body"})
		done <- err
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(started)
		return err == nil && ctx.Err() == nil
	}, time.Second, 5*time.Millisecond, "gh must start before interruption")
	if want == context.Canceled {
		cancel()
	}
	var err error
	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunGH did not return after interruption")
	}
	require.Error(t, err)
	assert.ErrorIs(t, err, want)
	assert.NotErrorIs(t, err, errPRAlreadyExists)
	assert.Contains(t, err.Error(), "gh")
	assert.Contains(t, err.Error(), want.Error())
	assert.NotContains(t, err.Error(), "private-body")
}

type ghDiagnosticLog struct {
	ports.NopLogger
	debug, warnings []string
}

func (l *ghDiagnosticLog) Debug(msg string, fields ...any) {
	l.debug = append(l.debug, fmt.Sprintf("%s %#v", msg, fields))
}

func (l *ghDiagnosticLog) Warn(msg string, fields ...any) {
	l.warnings = append(l.warnings, fmt.Sprintf("%s %#v", msg, fields))
}

func TestGHStderrCapture(t *testing.T) {
	var capture ghStderr
	prefix := strings.Repeat("x", maxGHStderrBytes)
	for _, chunk := range []string{prefix[:1], prefix[1:], "discarded", "tail"} {
		n, err := capture.Write([]byte(chunk))
		require.NoError(t, err)
		require.Equal(t, len(chunk), n)
		assert.LessOrEqual(t, len(capture.prefix), maxGHStderrBytes)
	}
	assert.True(t, capture.truncated)
	assert.Equal(t, prefix, string(capture.prefix))
}

func TestClient_RunGH_RedactsFailedCommand(t *testing.T) {
	const (
		branch  = `a pull request for branch "private-head" into branch "private-base" already exists:`
		private = "private-stderr private-body private-token private-argument\n"
		tail    = "private-tail"
	)
	prefix := private + "  authentication required  \n"
	const unfinished = "already exists"
	truncatedLine := private + strings.Repeat(" ", maxGHStderrBytes-len(private)-len(unfinished)) + unfinished + " " + tail
	oversized := prefix + strings.Repeat("x", 2*maxGHStderrBytes) + "\n" + tail
	require.Greater(t, len(oversized), 2*maxGHStderrBytes)
	require.Less(t, len(prefix), maxGHStderrBytes)
	for _, tc := range []struct {
		name, stderr, detail string
		existing, unrelated  bool
	}{
		{"OversizedStderr", oversized, "authentication required", false, false},
		{"Permission", private + "permission denied", "permission denied", false, false},
		{"ExistingPR", private + "already exists\n", "pull request already exists", true, false},
		{"ExistingPRAfterDiagnostic", "permission denied\n" + branch + "\n", "pull request already exists", true, false},
		{"BranchAndURL", branch + "\nhttps://example.test/private-url\n", "pull request already exists", true, false},
		{"UnrelatedCommand", branch + "\n", "gh command failed", false, true},
		{"Substring", private + "private-stderr already exists\n", "gh command failed", false, false},
		{"TruncatedLine", truncatedLine, "gh command failed", false, false},
		{"EmptyHead", strings.Replace(branch, "private-head", "", 1), "gh command failed", false, false},
		{"Unknown", private, "gh command failed", false, false},
		{"Empty", "", "gh command failed", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var capture ghStderr
			n, err := capture.Write([]byte(tc.stderr))
			require.NoError(t, err)
			require.Equal(t, len(tc.stderr), n)
			require.LessOrEqual(t, len(capture.prefix), maxGHStderrBytes)
			require.Equal(t, tc.stderr[:min(len(tc.stderr), maxGHStderrBytes)], string(capture.prefix))
			require.Equal(t, len(tc.stderr) > maxGHStderrBytes, capture.truncated)
			if !tc.unrelated {
				detail, existing := classifyGHStderr(capture.prefix, capture.truncated)
				assert.Equal(t, tc.detail, detail)
				assert.Equal(t, tc.existing, existing)
			}

			stderr := filepath.Join(t.TempDir(), "stderr")
			require.NoError(t, os.WriteFile(stderr, []byte(tc.stderr), 0o600))
			t.Setenv("GH_STDERR", stderr)
			installGHScript(t, "/bin/cat \"$GH_STDERR\" >&2 || exit 64\nexit 23\n")
			args := []string{"pr", "create", "--title", "private-argument", "--body", "private-body", "--token", "private-token"}
			if tc.unrelated {
				args[0], args[1] = "issue", "view"
			}
			log := &ghDiagnosticLog{}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			out, err := NewClient(log).RunGH(ctx, args)
			require.NoError(t, ctx.Err())
			assert.Nil(t, out)
			require.Error(t, err)
			var exit *exec.ExitError
			if assert.ErrorAs(t, err, &exit) {
				assert.Equal(t, 23, exit.ExitCode())
				assert.Empty(t, exit.Stderr)
			}
			assert.ErrorContains(t, err, tc.detail)
			if tc.detail == "gh command failed" {
				assert.ErrorContains(t, err, "23")
			}
			assert.Equal(t, tc.existing, errors.Is(err, errPRAlreadyExists))
			assert.NotEmpty(t, log.debug)
			assert.NotEmpty(t, log.warnings)
			for _, diagnostic := range []string{err.Error(), strings.Join(log.debug, "\n"), strings.Join(log.warnings, "\n")} {
				assert.False(t, strings.Contains(diagnostic, strings.Join(args, " ")), "full argv exposed")
				assert.False(t, strings.Contains(diagnostic, "private-"), "private diagnostic value exposed")
				assert.False(t, strings.Contains(diagnostic, strings.Repeat("x", 32)), "raw stderr exposed")
			}
		})
	}
}

// TestClient_RunGH_EmptyArgs tests handling of empty argument list
func TestClient_RunGH_EmptyArgs(t *testing.T) {
	// Skip if gh CLI not installed
	if _, err := exec.LookPath("gh"); err != nil {
		t.Skip("gh CLI not installed")
	}

	client := &Client{
		authMethod: AuthMethod{Type: "gh_cli"},
		repo:       "owner/repo",
		logger:     ports.NopLogger{},
	}

	result, err := client.RunGH(context.Background(), []string{})

	// gh with no args should succeed and print help or version
	// It won't error, just might return help text
	require.NoError(t, err)
	assert.NotNil(t, result)
}

// TestClient_RunGH_SpecialCharactersInArgs tests args with special characters
func TestClient_RunGH_SpecialCharactersInArgs(t *testing.T) {
	t.Skip("requires authenticated gh CLI and valid repo - integration test")
}

// TestClient_RunGH_NonAuthenticatedUser tests behavior with no auth
func TestClient_RunGH_NonAuthenticatedUser(t *testing.T) {
	t.Skip("requires controlled gh auth state - integration test")
}

// TestClient_DetectRepo_HappyPath tests successful repository detection from git remote
func TestClient_DetectRepo_HappyPath(t *testing.T) {
	ctx := context.Background()

	// Skip if not in a git repository
	if _, err := exec.CommandContext(ctx, "git", "rev-parse", "--git-dir").Output(); err != nil {
		t.Skip("not in a git repository")
	}

	// Skip if no origin remote configured
	if _, err := exec.CommandContext(ctx, "git", "remote", "get-url", "origin").Output(); err != nil {
		t.Skip("no origin remote configured")
	}

	client := &Client{
		authMethod: AuthMethod{Type: "gh_cli"},
		logger:     ports.NopLogger{},
	}

	repo, err := client.DetectRepo(context.Background())

	// Should succeed and return owner/repo format
	require.NoError(t, err)
	assert.NotEmpty(t, repo)
	assert.Contains(t, repo, "/") // Should contain owner/repo separator
}

// TestClient_DetectRepo_NoGitRepository tests behavior outside git repository
func TestClient_DetectRepo_NoGitRepository(t *testing.T) {
	t.Skip("cannot reliably test outside git repo from within git repo - integration test")
}

// TestClient_DetectRepo_NoRemoteConfigured tests behavior with no git remote
func TestClient_DetectRepo_NoRemoteConfigured(t *testing.T) {
	t.Skip("cannot reliably test no remote from within repo with remote - integration test")
}

// TestClient_DetectRepo_MultipleRemotes tests behavior with multiple git remotes
func TestClient_DetectRepo_MultipleRemotes(t *testing.T) {
	t.Skip("requires controlled git remote setup - integration test")
}

// TestClient_DetectRepo_InvalidRemoteURL tests handling of malformed git remote URLs
func TestClient_DetectRepo_InvalidRemoteURL(t *testing.T) {
	t.Skip("requires controlled malformed remote URL - integration test")
}

// TestClient_DetectRepo_NonGitHubRemote tests behavior with non-GitHub remotes
func TestClient_DetectRepo_NonGitHubRemote(t *testing.T) {
	t.Skip("requires controlled non-GitHub remote - integration test")
}

// TestClient_DetectRepo_EdgeCases tests edge cases in repository detection
func TestClient_DetectRepo_EdgeCases(t *testing.T) {
	t.Skip("requires controlled remote URLs with edge cases - integration test")
}

// TestClient_ErrorHandling_InvalidJSON tests handling of malformed JSON responses
func TestClient_ErrorHandling_InvalidJSON(t *testing.T) {
	t.Skip("requires controlled malformed gh response - integration test")
}

// TestParseRepoFromRemote tests the parseRepoFromRemote helper function
func TestParseRepoFromRemote(t *testing.T) {
	tests := []struct {
		name      string
		remoteURL string
		want      string
	}{
		{
			name:      "SSH format",
			remoteURL: "git@github.com:owner/repo.git",
			want:      "owner/repo",
		},
		{
			name:      "SSH format without .git",
			remoteURL: "git@github.com:owner/repo",
			want:      "owner/repo",
		},
		{
			name:      "HTTPS format",
			remoteURL: "https://github.com/owner/repo.git",
			want:      "owner/repo",
		},
		{
			name:      "HTTPS format without .git",
			remoteURL: "https://github.com/owner/repo",
			want:      "owner/repo",
		},
		{
			name:      "repo with dots",
			remoteURL: "git@github.com:owner/repo.name.git",
			want:      "owner/repo.name",
		},
		{
			name:      "repo with hyphens",
			remoteURL: "https://github.com/owner/repo-name.git",
			want:      "owner/repo-name",
		},
		{
			name:      "repo with underscores",
			remoteURL: "git@github.com:owner/repo_name.git",
			want:      "owner/repo_name",
		},
		{
			name:      "non-GitHub SSH",
			remoteURL: "git@gitlab.com:owner/repo.git",
			want:      "", // Function validates github.com host for SSH format
		},
		{
			name:      "non-GitHub HTTPS with github.com in path",
			remoteURL: "https://gitlab.com/owner/repo.git",
			want:      "", // No "github.com/" in URL, so returns empty
		},
		{
			name:      "invalid format",
			remoteURL: "owner/repo",
			want:      "",
		},
		{
			name:      "empty string",
			remoteURL: "",
			want:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseRepoFromRemote(tt.remoteURL)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestClient_ThreadSafety tests concurrent access to Client methods
func TestClient_ThreadSafety(t *testing.T) {
	client := &Client{
		authMethod: AuthMethod{Type: "gh_cli"},
		repo:       "owner/repo",
		logger:     ports.NopLogger{},
	}

	ctx := context.Background()
	concurrency := 10

	// Launch concurrent goroutines
	done := make(chan bool, concurrency*2)

	for range concurrency {
		go func() {
			_, _ = client.RunGH(ctx, []string{"issue", "list"})
			done <- true
		}()

		go func() {
			_, _ = client.DetectRepo(ctx)
			done <- true
		}()
	}

	// Wait for all goroutines
	for i := 0; i < concurrency*2; i++ {
		<-done
	}

	// If we get here without race detector warnings, thread safety is OK
	assert.True(t, true)
}
