package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

type ComposeService struct {
	Service string
	Name    string
	State   string
}

type ComposeUpResult struct {
	Services []ComposeService
}

type ComposeDownResult struct {
	OK bool
}

type ComposeAdapter struct {
	runner ComposeRunner
}

func newComposeAdapter(runner ComposeRunner) *ComposeAdapter {
	return &ComposeAdapter{runner: runner}
}

func (a *ComposeAdapter) ComposeUp(ctx context.Context, request ComposeRequest) (ComposeUpResult, error) {
	if err := validateComposeRequest(request, true); err != nil {
		return ComposeUpResult{}, err
	}

	configArgs := append(composeBaseArgs(request.File), "config", "--format", "json")
	configArgs = append(configArgs, request.Services...)
	resolved, configErr := a.runner.Run(ctx, configArgs)
	if configErr != nil {
		return ComposeUpResult{}, composeCommandError(ctx, configErr)
	}
	if err := validateResolvedCompose(resolved.Stdout, request); err != nil {
		return ComposeUpResult{}, err
	}

	args := composeBaseArgs(request.File)
	args = append(args, "up")
	if request.Detach {
		args = append(args, "--detach")
	}
	args = append(args, request.Services...)
	if _, err := a.runner.Run(ctx, args); err != nil {
		return ComposeUpResult{}, composeCommandError(ctx, err)
	}

	if err := ctx.Err(); err != nil {
		return ComposeUpResult{}, composeCommandError(ctx, err)
	}

	inventoryArgs := append(composeBaseArgs(request.File), "ps", "--all", "--format", "json")
	inventoryArgs = append(inventoryArgs, request.Services...)
	output, err := a.runner.Run(ctx, inventoryArgs)
	if err != nil {
		return ComposeUpResult{}, composeCommandError(ctx, err)
	}
	services, err := decodeComposeServices(output.Stdout)
	if err != nil {
		return ComposeUpResult{}, composeFailure("docker compose: invalid response", err)
	}
	return ComposeUpResult{Services: services}, nil
}

func (a *ComposeAdapter) ComposeDown(ctx context.Context, request ComposeRequest) (ComposeDownResult, error) {
	if err := validateComposeRequest(request, false); err != nil {
		return ComposeDownResult{}, err
	}

	args := append(composeBaseArgs(request.File), "down")
	if request.Volumes {
		args = append(args, "--volumes")
	}
	if _, err := a.runner.Run(ctx, args); err != nil {
		return ComposeDownResult{}, composeCommandError(ctx, err)
	}
	return ComposeDownResult{OK: true}, nil
}

func validateResolvedCompose(raw string, request ComposeRequest) error {
	var project struct {
		Services map[string]struct {
			Privileged  bool   `json:"privileged"`
			NetworkMode string `json:"network_mode"`
			Volumes     []struct {
				Type   string `json:"type"`
				Source string `json:"source"`
			}
		}
		Volumes map[string]struct {
			DriverOpts map[string]any `json:"driver_opts"`
		}
	}
	if err := json.Unmarshal([]byte(raw), &project); err != nil || len(project.Services) == 0 {
		return composeFailure("docker compose: invalid resolved configuration", nil)
	}
	for _, service := range project.Services {
		if service.Privileged || service.NetworkMode == "host" {
			return invalidInputError("file", "Compose services must not use privileged mode or host networking")
		}
		for _, mount := range service.Volumes {
			if mount.Type == "bind" && !composeBindAllowed(mount.Source, request) {
				return invalidInputError("file", "Compose bind source is outside the allowed roots")
			}
		}
	}
	for _, volume := range project.Volumes {
		if len(volume.DriverOpts) != 0 {
			return invalidInputError("file", "Compose volume driver options are not supported")
		}
	}
	return nil
}

func composeBindAllowed(source string, request ComposeRequest) bool {
	if !filepath.IsAbs(source) {
		source = filepath.Join(filepath.Dir(request.File), source)
	}
	path, err := canonicalComposeBind(source)
	if err != nil {
		return false
	}
	for _, root := range request.BindRoots {
		if pathWithin(root, path) {
			return true
		}
	}
	return false
}

// Compose can create a missing bind directory. Resolve its nearest existing
// ancestor and reject dangling symlinks before checking containment.
func canonicalComposeBind(source string) (string, error) {
	ancestor := filepath.Clean(source)
	var suffix []string
	for {
		resolved, err := canonicalExisting(ancestor)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return resolved, nil
		}
		if _, statErr := os.Lstat(ancestor); !errors.Is(statErr, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", err
		}
		suffix = append(suffix, filepath.Base(ancestor))
		ancestor = parent
	}
}

func composeBaseArgs(file string) []string {
	return []string{"docker", "compose", "-f", file}
}

func validateComposeRequest(request ComposeRequest, validateServices bool) error {
	if request.File == "" || strings.HasPrefix(request.File, "-") || containsComposeMetacharacter(request.File) {
		return invalidInputError("file", "unsafe value")
	}
	if !validateServices {
		return nil
	}
	for _, service := range request.Services {
		if !composeServicePattern.MatchString(service) {
			return invalidInputError("services", "unsafe value")
		}
	}
	return nil
}

func containsComposeMetacharacter(value string) bool {
	return strings.ContainsAny(value, ";|&`$<>\n\r\x00")
}

func composeCommandError(ctx context.Context, cause error) error {
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) || ctx.Err() != nil {
		contextCause := ctx.Err()
		if contextCause == nil {
			contextCause = cause
		}
		return composeFailure("docker compose: command failed", contextCause)
	}
	var executableError *exec.Error
	if errors.As(cause, &executableError) && errors.Is(executableError.Err, exec.ErrNotFound) {
		return composeFailure("docker compose: executable unavailable", cause)
	}
	return composeFailure("docker compose: command failed", cause)
}

func composeFailure(message string, cause error) error {
	causes := []error{sdk.ErrOperationFailed}
	if cause != nil {
		causes = append(causes, cause)
	}
	return &dockerBoundaryError{message: message, causes: causes}
}

func decodeComposeServices(raw string) ([]ComposeService, error) {
	services := make([]ComposeService, 0)
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	for decoder.More() {
		var message json.RawMessage
		if err := decoder.Decode(&message); err != nil {
			return nil, fmt.Errorf("decode compose inventory: %w", err)
		}
		trimmed := bytes.TrimSpace(message)
		if len(trimmed) > 0 && trimmed[0] == '[' {
			var batch []ComposeService
			if err := json.Unmarshal(trimmed, &batch); err != nil {
				return nil, fmt.Errorf("decode compose inventory array: %w", err)
			}
			services = append(services, batch...)
			continue
		}
		var service ComposeService
		if err := json.Unmarshal(trimmed, &service); err != nil {
			return nil, fmt.Errorf("decode compose inventory item: %w", err)
		}
		services = append(services, service)
	}
	for i := range services {
		if services[i].Service == "" || services[i].Name == "" || services[i].State == "" {
			return nil, errors.New("incomplete compose service")
		}
	}
	return services, nil
}
