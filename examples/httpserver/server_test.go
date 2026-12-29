package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestServerRoutes(t *testing.T) {
	t.Parallel()

	srv := NewServer("127.0.0.1:0", testLogger())

	tests := []struct {
		name       string
		method     string
		target     string
		wantStatus int
		wantBody   string
		wantAllow  string
	}{
		{
			name:       "index returns greeting",
			method:     http.MethodGet,
			target:     "/",
			wantStatus: http.StatusOK,
			wantBody:   "Hello, World!\n",
		},
		{
			name:       "health returns ok json",
			method:     http.MethodGet,
			target:     "/health",
			wantStatus: http.StatusOK,
			wantBody:   `{"status":"ok"}` + "\n",
		},
		{
			name:       "health rejects post",
			method:     http.MethodPost,
			target:     "/health",
			wantStatus: http.StatusMethodNotAllowed,
			wantAllow:  http.MethodGet + ", " + http.MethodHead,
		},
		{
			name:       "root pattern does not match subpaths",
			method:     http.MethodGet,
			target:     "/extra",
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.target, http.NoBody)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			require.Equal(t, tc.wantStatus, rec.Code)
			if tc.wantBody != "" {
				require.Equal(t, tc.wantBody, rec.Body.String())
			}
			if tc.wantAllow != "" {
				require.Equal(t, tc.wantAllow, rec.Header().Get("Allow"))
			}
			if tc.wantStatus == http.StatusOK && tc.target == "/health" {
				var body map[string]string
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				require.Equal(t, "ok", body["status"])
			}
		})
	}
}

func TestNewServerNilLoggerUsesDefault(t *testing.T) {
	t.Parallel()

	srv := NewServer("127.0.0.1:0", nil)
	require.NotNil(t, srv.logger)
}

func TestServerLifecycleAndGracefulDrain(t *testing.T) {
	t.Parallel()

	srv := NewServer("127.0.0.1:0", testLogger())
	mux, ok := srv.Handler().(*http.ServeMux)
	require.True(t, ok)

	started := make(chan struct{})
	release := make(chan struct{})
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
		_, err := w.Write([]byte("done"))
		require.NoError(t, err)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test listener bound explicitly
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.serve(ctx, ln)
	}()

	baseURL := "http://" + ln.Addr().String()

	// Verify live serving over TCP.
	healthReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/health", http.NoBody)
	require.NoError(t, err)
	healthResp, err := http.DefaultClient.Do(healthReq)
	require.NoError(t, err)
	healthBody, err := io.ReadAll(healthResp.Body)
	require.NoError(t, err)
	require.NoError(t, healthResp.Body.Close())
	require.Equal(t, http.StatusOK, healthResp.StatusCode)
	require.JSONEq(t, `{"status":"ok"}`, strings.TrimSpace(string(healthBody)))

	// Start an in-flight request, then trigger shutdown before it completes.
	reqCtx, cancelReq := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelReq()
	slowReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/slow", http.NoBody)
	require.NoError(t, err)

	slowResult := make(chan string, 1)
	slowErr := make(chan error, 1)
	go func() {
		resp, reqErr := http.DefaultClient.Do(slowReq)
		if reqErr != nil {
			slowErr <- reqErr
			return
		}
		defer resp.Body.Close()
		b, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			slowErr <- readErr
			return
		}
		slowResult <- string(b)
	}()

	select {
	case <-started:
	case <-reqCtx.Done():
		t.Fatal("slow handler did not start before test deadline")
	}

	cancel() // trigger server shutdown while /slow is in flight
	close(release)

	select {
	case err := <-serveDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("server did not shut down cleanly within deadline")
	}

	select {
	case err := <-slowErr:
		require.NoError(t, err)
	case body := <-slowResult:
		require.Equal(t, "done", body)
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight request was not drained cleanly")
	}
}

func TestServerShutdownTimeoutForceCloses(t *testing.T) {
	t.Parallel()

	srv := NewServer("127.0.0.1:0", testLogger())
	srv.shutdownTimeout = 50 * time.Millisecond

	mux, ok := srv.Handler().(*http.ServeMux)
	require.True(t, ok)

	started := make(chan struct{})
	mux.HandleFunc("GET /block", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test listener bound explicitly
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.serve(ctx, ln)
	}()

	reqCtx, cancelReq := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelReq()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+ln.Addr().String()+"/block", http.NoBody)
	require.NoError(t, err)

	go func() {
		resp, reqErr := http.DefaultClient.Do(req)
		if reqErr == nil {
			resp.Body.Close()
		}
	}()

	select {
	case <-started:
	case <-reqCtx.Done():
		t.Fatal("blocking handler did not start")
	}

	cancel()

	select {
	case err := <-serveDone:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(3 * time.Second):
		t.Fatal("server did not force-close after shutdown timeout")
	}
}

func TestRunFailsWhenAddressInUse(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test listener bound explicitly
	require.NoError(t, err)
	defer ln.Close()

	srv := NewServer(ln.Addr().String(), testLogger())
	err = srv.Run(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "listen on")
}

func TestRunConfigValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
	}{
		{name: "unknown flag", args: []string{"--bogus"}},
		{name: "zero shutdown timeout", args: []string{"--shutdown-timeout", "0s"}},
		{name: "negative shutdown timeout", args: []string{"--shutdown-timeout", "-1s"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := run(ctx, tc.args, testLogger())
			require.Error(t, err)
		})
	}
}
