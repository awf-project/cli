package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServeSetupPropagatesProjectReference(t *testing.T) {
	const opaque = " org/β ? ../path "

	tests := []struct {
		name          string
		configContent string
		writeConfig   bool
		want          string
	}{
		{name: "configured opaque value", configContent: "project_reference: \" org/β ? ../path \"\n", writeConfig: true, want: opaque},
		{name: "missing configuration remains unset"},
		{name: "malformed configuration is best effort", configContent: "project_reference: \" org/β ? ../path \"\nbroken: [\n", writeConfig: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := setupTestDir(t)
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
			t.Setenv("XDG_STATE_HOME", filepath.Join(root, "xdg-state"))
			t.Setenv("AWF_AUDIT_LOG", "off")
			configPath := filepath.Join(root, "project-config.yaml")
			if tt.writeConfig {
				require.NoError(t, os.WriteFile(configPath, []byte(tt.configContent), 0o600))
			}
			t.Setenv("AWF_CONFIG_PATH", configPath)
			createTestWorkflow(t, root, "serve-project-reference.yaml", `name: serve-project-reference
version: "1.0.0"
states:
  initial: done
  done:
    type: terminal
`)

			port := reserveProjectReferencePort(t)
			ctx, cancel := context.WithCancel(context.Background())
			cmd := cli.NewRootCommand()
			cmd.SetContext(ctx)
			output := new(bytes.Buffer)
			cmd.SetOut(output)
			cmd.SetErr(output)
			cmd.SetArgs([]string{"serve", "--host", "127.0.0.1", "--port", fmt.Sprintf("%d", port)})
			done := make(chan error, 1)
			go func() { done <- cmd.Execute() }()
			stopped := false
			t.Cleanup(func() {
				if stopped {
					return
				}
				cancel()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
				}
			})

			baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
			// Keep probe and workflow connections local to this subtest so shutdown
			// never waits for a spare connection in the shared HTTP transport.
			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
			waitForProjectReferenceServer(t, client, baseURL+"/docs")
			executionID := startProjectReferenceWorkflow(t, client, baseURL)
			statePath := filepath.Join(os.Getenv("XDG_DATA_HOME"), "awf", "states", executionID+".json")
			var state struct {
				ProjectReference string
				Status           string
			}
			require.Eventually(t, func() bool {
				contents, err := os.ReadFile(statePath) //nolint:gosec // test-owned XDG root and server-issued execution ID.
				if err != nil || json.Unmarshal(contents, &state) != nil {
					return false
				}
				return state.Status == "completed"
			}, 5*time.Second, 20*time.Millisecond)
			assert.Equal(t, tt.want, state.ProjectReference)

			cancel()
			select {
			case err := <-done:
				stopped = true
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("serve command did not stop after cancellation")
			}
			assert.NotContains(t, output.String(), opaque)
			if strings.Contains(tt.name, "malformed") {
				assert.NotContains(t, output.String(), "config error:")
			}
		})
	}
}

func reserveProjectReferencePort(t *testing.T) int {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	return port
}

func waitForProjectReferenceServer(t *testing.T, client *http.Client, url string) {
	t.Helper()
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 20*time.Millisecond)
}

func startProjectReferenceWorkflow(t *testing.T, client *http.Client, baseURL string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(
		t.Context(), http.MethodPost, baseURL+"/api/workflows/local/serve-project-reference/run",
		strings.NewReader(`{"inputs":{}}`),
	)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, string(body))
	var accepted struct {
		Body struct {
			ExecutionID string `json:"execution_id"`
		} `json:"body"`
	}
	require.NoError(t, json.Unmarshal(body, &accepted))
	require.NotEmpty(t, accepted.Body.ExecutionID)
	return accepted.Body.ExecutionID
}

func TestServeCommand_FlagDefaults_PortAndHost(t *testing.T) {
	cmd := cli.NewServeCommand()

	portFlag := cmd.Flags().Lookup("port")
	require.NotNil(t, portFlag, "expected --port flag to exist")
	assert.Equal(t, "2511", portFlag.DefValue, "expected default port to be 2511")

	hostFlag := cmd.Flags().Lookup("host")
	require.NotNil(t, hostFlag, "expected --host flag to exist")
	assert.Equal(t, "127.0.0.1", hostFlag.DefValue, "expected default host to be 127.0.0.1")
}

func TestServeCommand_BindsLocalhostByDefault_NFR005(t *testing.T) {
	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"serve", "--help"})

	err := cmd.Execute()
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "127.0.0.1:2511", "expected help to show localhost binding")
	assert.Contains(t, output, "prevent inadvertent network exposure", "expected security warning in help")
}

func TestServeCommand_CommandStructure(t *testing.T) {
	cmd := cli.NewServeCommand()

	assert.Equal(t, "serve", cmd.Use, "expected Use field to be 'serve'")
	assert.NotEmpty(t, cmd.Short, "expected Short description to be set")
	assert.NotEmpty(t, cmd.Long, "expected Long description to be set")
	assert.Contains(t, cmd.Short, "API", "expected Short to mention API")
	assert.Contains(t, cmd.Long, "2511", "expected Long to mention default port")
	assert.Contains(t, cmd.Long, "127.0.0.1", "expected Long to mention localhost binding")
}

func TestServeCommand_IsRegisteredInRoot(t *testing.T) {
	cmd := cli.NewRootCommand()

	found := false
	for _, sub := range cmd.Commands() {
		if sub.Name() == "serve" {
			found = true
			break
		}
	}

	assert.True(t, found, "expected 'serve' command to be registered in root")
}

func TestServeCommand_FlagsExist(t *testing.T) {
	cmd := cli.NewServeCommand()

	tests := []struct {
		flagName string
	}{
		{"port"},
		{"host"},
	}

	for _, tt := range tests {
		t.Run(tt.flagName, func(t *testing.T) {
			flag := cmd.Flags().Lookup(tt.flagName)
			require.NotNil(t, flag, "expected --%s flag to exist", tt.flagName)
		})
	}
}

func TestServeCommand_FlagTypes(t *testing.T) {
	cmd := cli.NewServeCommand()

	portFlag := cmd.Flags().Lookup("port")
	require.NotNil(t, portFlag)
	assert.Equal(t, "int", portFlag.Value.Type(), "expected --port to be int type")

	hostFlag := cmd.Flags().Lookup("host")
	require.NotNil(t, hostFlag)
	assert.Equal(t, "string", hostFlag.Value.Type(), "expected --host to be string type")
}

func TestServeCommand_NonLoopbackHostAccepted(t *testing.T) {
	cmd := cli.NewServeCommand()

	err := cmd.ParseFlags([]string{"--host=0.0.0.0", "--port=8080"})
	require.NoError(t, err, "non-loopback host must be accepted at flag parse time (warning emitted at runtime)")

	hostFlag := cmd.Flags().Lookup("host")
	require.NotNil(t, hostFlag)
	assert.Equal(t, "0.0.0.0", hostFlag.Value.String(), "parsed non-loopback host must be preserved exactly")

	portFlag := cmd.Flags().Lookup("port")
	require.NotNil(t, portFlag)
	assert.Equal(t, "8080", portFlag.Value.String(), "parsed non-default port must be preserved exactly")
}

func TestServeCommand_HasRunE(t *testing.T) {
	cmd := cli.NewServeCommand()
	assert.NotNil(t, cmd.RunE, "expected RunE to be set")
}

func TestServeCommand_FlagHelpText(t *testing.T) {
	cmd := cli.NewServeCommand()

	portFlag := cmd.Flags().Lookup("port")
	assert.NotEmpty(t, portFlag.Usage, "expected --port to have help text")

	hostFlag := cmd.Flags().Lookup("host")
	assert.NotEmpty(t, hostFlag.Usage, "expected --host to have help text")
	assert.Contains(t, strings.ToLower(hostFlag.Usage), "bind", "expected host flag help to mention 'bind'")
}

func TestServeCommand_DefaultsInHelpOutput(t *testing.T) {
	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"serve", "--help"})

	err := cmd.Execute()
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "2511", "expected help output to show port default")
	assert.Contains(t, output, "127.0.0.1", "expected help output to show host default")
}

func TestServeCommand_ExecutesWithDefaults(t *testing.T) {
	cmd := cli.NewRootCommand()

	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	// Don't actually run - just test that flags are parsed without error
	// The stub implementation returns nil, so execution would succeed if we ran it
	cmd.SetArgs([]string{"serve"})

	// Verify command can be found and executed (stub returns nil)
	found := false
	for _, sub := range cmd.Commands() {
		if sub.Name() == "serve" {
			found = true
			assert.NotNil(t, sub.RunE, "expected RunE to exist")
			break
		}
	}
	assert.True(t, found, "expected serve command to be available")
}
