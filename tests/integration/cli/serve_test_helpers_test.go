//go:build integration

package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/stretchr/testify/require"
)

func startServeForTest(t *testing.T) string {
	t.Helper()
	return startServeWithOutput(t, io.Discard)
}

func startServeWithOutput(t *testing.T, output io.Writer) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	ctx, cancel := context.WithCancel(t.Context())
	cmd := cli.NewRootCommand()
	cmd.SetContext(ctx)
	cmd.SetOut(output)
	cmd.SetErr(output)
	cmd.SetArgs([]string{"serve", "--host", "127.0.0.1", "--port", fmt.Sprintf("%d", port)})

	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()
	t.Cleanup(func() {
		http.DefaultClient.CloseIdleConnections()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("serve command did not stop")
		}
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	require.Eventually(t, func() bool {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/docs", nil)
		if reqErr != nil {
			return false
		}
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond, "serve did not become ready")

	return baseURL
}

func postRun(t *testing.T, baseURL, identifier string) string {
	t.Helper()

	url := fmt.Sprintf("%s/api/workflows/%s/run", baseURL, identifier)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader([]byte(`{"inputs":{}}`)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, resp.StatusCode, "run rejected: %s", body)

	var out struct {
		Body struct {
			ExecutionID string `json:"execution_id"`
		} `json:"body"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	require.NotEmpty(t, out.Body.ExecutionID)
	return out.Body.ExecutionID
}

func waitForTerminalStatus(t *testing.T, baseURL, execID string) string {
	t.Helper()

	var status string
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/executions/"+execID, nil)
		if err != nil {
			return false
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return false
		}
		var out struct {
			Body struct {
				Status string `json:"status"`
			} `json:"body"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return false
		}
		status = out.Body.Status
		return status == "completed" || status == "failed" || status == "cancelled"
	}, 30*time.Second, 100*time.Millisecond, "execution %s did not reach a terminal status", execID)
	return status
}
