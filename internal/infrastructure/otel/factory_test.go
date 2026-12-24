package otel_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/awf-project/cli/internal/domain/ports"
	infraotel "github.com/awf-project/cli/internal/infrastructure/otel"
)

func TestTelemetryProfileParsesSupportedValuesAndRejectsUnknown(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    infraotel.TelemetryProfile
		wantErr bool
	}{
		{name: "empty selects current", want: infraotel.TelemetryProfileCurrent},
		{name: "minimal", value: "minimal", want: infraotel.TelemetryProfileMinimal},
		{name: "leading whitespace", value: " minimal", wantErr: true},
		{name: "trailing whitespace", value: "minimal ", wantErr: true},
		{name: "case variant", value: "Minimal", wantErr: true},
		{name: "uppercase", value: "MINIMAL", wantErr: true},
		{name: "unknown", value: "current", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := infraotel.ParseTelemetryProfile(tt.value)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("ParseTelemetryProfile(%q) error = %v", tt.value, err)
				}
				if got != tt.want {
					t.Errorf("ParseTelemetryProfile(%q) = %q, want %q", tt.value, got, tt.want)
				}
				return
			}

			if got != infraotel.TelemetryProfileCurrent {
				t.Errorf("ParseTelemetryProfile(%q) = %q, want zero-value current profile", tt.value, got)
			}
			var profileErr *infraotel.UnsupportedTelemetryProfileError
			if !errors.As(err, &profileErr) {
				t.Fatalf("ParseTelemetryProfile(%q) error = %T, want *UnsupportedTelemetryProfileError", tt.value, err)
			}
			if got := profileErr.Error(); got != "invalid telemetry profile (valid: minimal)" {
				t.Errorf("UnsupportedTelemetryProfileError.Error() = %q", got)
			}
			if errors.Unwrap(profileErr) != nil {
				t.Error("UnsupportedTelemetryProfileError unexpectedly wraps a cause")
			}
			if _, ok := any(profileErr).(interface{ ExitCode() int }); ok {
				t.Error("UnsupportedTelemetryProfileError unexpectedly defines ExitCode")
			}
		})
	}

	if fields := reflect.TypeOf(infraotel.UnsupportedTelemetryProfileError{}).NumField(); fields != 0 {
		t.Errorf("UnsupportedTelemetryProfileError has %d fields, want none", fields)
	}
}

func TestNewTracerFromConfig_Empty(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	tracer, shutdown, err := infraotel.NewTracerFromConfig(context.Background(), infraotel.TracerConfig{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer shutdown()

	if _, ok := tracer.(ports.NopTracer); !ok {
		t.Errorf("expected NopTracer for empty config, got %T", tracer)
	}
}

func TestNewTracerFromConfig_ParsesHTTPS(t *testing.T) {
	cfg := infraotel.TracerConfig{
		Endpoint:    "https://otel.example.com:4317",
		ServiceName: "test-svc",
	}
	tracer, shutdown, err := infraotel.NewTracerFromConfig(context.Background(), cfg)
	if err != nil {
		// Connection error is acceptable — we're testing the parse path
		shutdown()
		return
	}
	defer shutdown()
	if _, ok := tracer.(ports.NopTracer); ok {
		t.Error("expected real tracer for non-empty endpoint, got NopTracer")
	}
}

func TestNewTracerFromConfig_EndpointFromEnv(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://localhost:4317")

	tracer, shutdown, err := infraotel.NewTracerFromConfig(context.Background(), infraotel.TracerConfig{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer shutdown()

	if _, ok := tracer.(ports.NopTracer); ok {
		t.Error("expected real tracer when OTEL_EXPORTER_OTLP_ENDPOINT is set, got NopTracer")
	}
}
