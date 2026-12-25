package otel

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/awf-project/cli/internal/domain/ports"
)

type TelemetryProfile string

const (
	TelemetryProfileCurrent TelemetryProfile = ""
	TelemetryProfileMinimal TelemetryProfile = "minimal"
)

type UnsupportedTelemetryProfileError struct{}

func (*UnsupportedTelemetryProfileError) Error() string {
	return "invalid telemetry profile (valid: minimal)"
}

func ParseTelemetryProfile(value string) (TelemetryProfile, error) {
	switch value {
	case string(TelemetryProfileCurrent):
		return TelemetryProfileCurrent, nil
	case string(TelemetryProfileMinimal):
		return TelemetryProfileMinimal, nil
	default:
		return TelemetryProfileCurrent, &UnsupportedTelemetryProfileError{}
	}
}

// TracerConfig holds parameters for creating an OpenTelemetry tracer.
type TracerConfig struct {
	Endpoint    string
	ServiceName string
	Profile     TelemetryProfile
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

	if _, err := ParseTelemetryProfile(string(cfg.Profile)); err != nil {
		return ports.NopTracer{}, noop, err
	}

	cfg = resolveFromEnv(cfg)
	if cfg.Endpoint == "" {
		return ports.NopTracer{}, noop, nil
	}

	tp, err := NewTracerProvider(ctx, providerConfigFromTracerConfig(cfg))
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

// providerConfigFromTracerConfig builds the provider DTO without initializing
// an exporter. Keeping this mapping pure lets the factory contract be checked
// independently of provider behavior.
func providerConfigFromTracerConfig(cfg TracerConfig) Config {
	endpoint := cfg.Endpoint
	insecure := true
	if strings.HasPrefix(endpoint, "https://") {
		endpoint = strings.TrimPrefix(endpoint, "https://")
		insecure = false
	} else if strings.HasPrefix(endpoint, "http://") {
		endpoint = strings.TrimPrefix(endpoint, "http://")
	}
	if root, ok := strings.CutSuffix(endpoint, "/"); ok && !strings.ContainsAny(root, "/?#") {
		endpoint = root
	}

	return Config{
		Endpoint:    endpoint,
		ServiceName: cfg.ServiceName,
		Insecure:    insecure,
		Profile:     cfg.Profile,
	}
}

// resolveFromEnv fills the values cfg leaves empty from the standard
// OpenTelemetry environment variables. ServiceName always ends up set ("awf"
// by default); Endpoint stays empty when no variable provides one.
func resolveFromEnv(cfg TracerConfig) TracerConfig {
	return TracerConfig{
		Endpoint:    firstNonEmpty(cfg.Endpoint, os.Getenv(envTracesEndpoint), os.Getenv(envEndpoint)),
		ServiceName: firstNonEmpty(cfg.ServiceName, os.Getenv(envServiceName), "awf"),
		Profile:     cfg.Profile,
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
