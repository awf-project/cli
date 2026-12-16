package otel

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/awf-project/cli/internal/domain/ports"
)

// TracerConfig holds parameters for creating an OpenTelemetry tracer.
type TracerConfig struct {
	Endpoint    string
	ServiceName string
}

// Standard OpenTelemetry environment variables, read when the config leaves a
// value empty, so one shell setting can enable tracing for every project.
const (
	envTracesEndpoint = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	envEndpoint       = "OTEL_EXPORTER_OTLP_ENDPOINT"
	envServiceName    = "OTEL_SERVICE_NAME"
)

// NewTracerFromConfig creates a tracer from the given config.
// An empty Endpoint falls back to OTEL_EXPORTER_OTLP_TRACES_ENDPOINT, then
// OTEL_EXPORTER_OTLP_ENDPOINT; an empty ServiceName falls back to
// OTEL_SERVICE_NAME, then "awf". Returns NopTracer when no endpoint is found
// (tracing disabled). The caller must defer the returned shutdown func.
func NewTracerFromConfig(ctx context.Context, cfg TracerConfig) (ports.Tracer, func(), error) {
	noop := func() {}

	cfg = resolveFromEnv(cfg)
	if cfg.Endpoint == "" {
		return ports.NopTracer{}, noop, nil
	}

	endpoint := cfg.Endpoint
	insecure := true
	if strings.HasPrefix(endpoint, "https://") {
		endpoint = strings.TrimPrefix(endpoint, "https://")
		insecure = false
	} else if strings.HasPrefix(endpoint, "http://") {
		endpoint = strings.TrimPrefix(endpoint, "http://")
	}

	serviceName := cfg.ServiceName

	tp, err := NewTracerProvider(ctx, Config{
		Endpoint:    endpoint,
		ServiceName: serviceName,
		Insecure:    insecure,
	})
	if err != nil {
		return ports.NopTracer{}, noop, err
	}

	var once sync.Once
	shutdown := func() {
		once.Do(func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = tp.Shutdown(shutdownCtx) //nolint:errcheck // best-effort shutdown; caller cannot act on this
		})
	}

	return tp, shutdown, nil
}

// resolveFromEnv fills the values cfg leaves empty from the standard
// OpenTelemetry environment variables. ServiceName always ends up set ("awf"
// by default); Endpoint stays empty when no variable provides one.
func resolveFromEnv(cfg TracerConfig) TracerConfig {
	return TracerConfig{
		Endpoint:    firstNonEmpty(cfg.Endpoint, os.Getenv(envTracesEndpoint), os.Getenv(envEndpoint)),
		ServiceName: firstNonEmpty(cfg.ServiceName, os.Getenv(envServiceName), "awf"),
	}
}

// firstNonEmpty returns the first non-empty value, or "" if there is none.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
