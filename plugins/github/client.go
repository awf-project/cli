package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/awf-project/cli/internal/domain/ports"
)

const (
	maxGHStderrBytes = 4096
	ghFailure        = "gh command failed"
)

var (
	errPRAlreadyExists = errors.New("pull request already exists")
	existingPRLine     = regexp.MustCompile(`^a pull request for branch "[^"\r\n]+" into branch "[^"\r\n]+" already exists:$`)
)

type ghStderr struct {
	prefix    []byte
	truncated bool
}

// Report a full write so the child can drain stderr even after the limit.
func (w *ghStderr) Write(p []byte) (int, error) {
	n := min(len(p), maxGHStderrBytes-len(w.prefix))
	w.prefix = append(w.prefix, p[:n]...)
	w.truncated = w.truncated || n < len(p)
	return len(p), nil
}

func classifyGHStderr(prefix []byte, truncated bool) (detail string, existingPR bool) {
	if truncated {
		prefix = prefix[:bytes.LastIndexByte(prefix, '\n')+1]
	}
	// A later existing-PR line must survive earlier diagnostics for the write handler.
	detail = ghFailure
	for line := range strings.SplitSeq(string(prefix), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "already exists", existingPRLine.MatchString(line):
			return errPRAlreadyExists.Error(), true
		case detail == ghFailure && (line == "authentication required" || line == "permission denied"):
			detail = line
		}
	}
	return detail, false
}

// Keep OS errors available to callers without printing paths or command data.
type ghCommandError struct {
	message string
	cause   error
}

func (e *ghCommandError) Error() string { return e.message }
func (e *ghCommandError) Unwrap() error { return e.cause }

func ghFailureError(ctx context.Context, args []string, stderr *ghStderr, cause error) error {
	if interrupted := ctx.Err(); interrupted != nil {
		return &ghCommandError{ghFailure + ": " + interrupted.Error(), errors.Join(interrupted, cause)}
	}
	var exit *exec.ExitError
	if !errors.As(cause, &exit) || exit.ExitCode() < 0 {
		return &ghCommandError{ghFailure, cause}
	}
	message := fmt.Sprintf("%s (exit code %d)", ghFailure, exit.ExitCode())
	detail, existing := classifyGHStderr(stderr.prefix, stderr.truncated)
	if existing {
		if len(args) < 2 || args[0] != "pr" || args[1] != "create" {
			return &ghCommandError{message, cause}
		}
		cause = errors.Join(cause, errPRAlreadyExists)
	}
	if detail != ghFailure {
		message += ": " + detail
	}
	return &ghCommandError{message, cause}
}

// Client wraps GitHub API interactions via gh CLI and HTTP API with authentication fallback.
// Provides structured JSON output parsing and automatic repository detection.
type Client struct {
	// authMethod stores the detected authentication method (gh_cli, token, or none)
	authMethod AuthMethod

	// repo holds the GitHub repository in "owner/repo" format (auto-detected or explicit)
	repo string

	// repoOnce ensures repository detection runs exactly once
	repoOnce sync.Once

	// repoErr stores any error from repository detection
	repoErr error

	// logger provides structured logging for client operations
	logger ports.Logger
}

func NewClient(logger ports.Logger) *Client {
	return &Client{
		logger: logger,
	}
}

// RunGH returns gh stdout and exposes only recognized diagnostics on failure.
func (c *Client) RunGH(ctx context.Context, args []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	// A descendant can keep stdout and stderr open after gh is killed.
	cmd.WaitDelay = 100 * time.Millisecond

	var stdout bytes.Buffer
	var stderr ghStderr
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if c.logger != nil {
		c.logger.Debug("executing gh command")
	}

	if err := cmd.Run(); err != nil {
		failure := ghFailureError(ctx, args, &stderr, err)
		if c.logger != nil {
			c.logger.Warn(failure.Error())
		}
		return nil, failure
	}

	return stdout.Bytes(), nil
}

// DetectRepo extracts owner/repo from the origin remote.
func (c *Client) DetectRepo(ctx context.Context) (string, error) {
	c.repoOnce.Do(func() {
		out, err := exec.CommandContext(ctx, "git", "remote", "get-url", "origin").Output()
		if err != nil {
			c.repoErr = fmt.Errorf("detect repo: %w", err)
			return
		}

		repo := parseRepoFromRemote(strings.TrimSpace(string(out)))
		if repo == "" {
			c.repoErr = fmt.Errorf("detect repo: cannot parse remote URL %q", string(out))
			return
		}

		c.repo = repo
	})
	return c.repo, c.repoErr
}

// parseRepoFromRemote extracts "owner/repo" from a git remote URL.
// Supports SSH (git@github.com:owner/repo.git) and HTTPS (https://github.com/owner/repo.git).
func parseRepoFromRemote(remoteURL string) string {
	// SSH format: git@github.com:owner/repo.git
	if strings.HasPrefix(remoteURL, "git@") {
		parts := strings.SplitN(remoteURL, ":", 2)
		if len(parts) == 2 && strings.Contains(parts[0], "github.com") {
			return strings.TrimSuffix(parts[1], ".git")
		}
	}

	// HTTPS format: https://github.com/owner/repo.git
	if strings.Contains(remoteURL, "github.com/") {
		idx := strings.Index(remoteURL, "github.com/")
		repo := remoteURL[idx+len("github.com/"):]
		return strings.TrimSuffix(repo, ".git")
	}

	return ""
}
