package otel

import (
	"context"
	"testing"

	"github.com/awf-project/cli/internal/domain/ports"
)

func TestResolveFromEnv(t *testing.T) {
	tests := []struct {
		name           string
		cfg            TracerConfig
		tracesEndpoint string
		endpoint       string
		serviceName    string
		want           TracerConfig
	}{
		{
			name: "nothing set disables tracing and defaults the service name",
			want: TracerConfig{Endpoint: "", ServiceName: "awf"},
		},
		{
			name:        "generic endpoint and service name from env",
			endpoint:    "http://localhost:4317",
			serviceName: "ofisi",
			want:        TracerConfig{Endpoint: "http://localhost:4317", ServiceName: "ofisi"},
		},
		{
			name:           "traces endpoint wins over the generic one",
			tracesEndpoint: "http://traces:4317",
			endpoint:       "http://generic:4317",
			want:           TracerConfig{Endpoint: "http://traces:4317", ServiceName: "awf"},
		},
		{
			name:           "explicit config wins over env",
			cfg:            TracerConfig{Endpoint: "collector:4317", ServiceName: "orstra"},
			tracesEndpoint: "http://traces:4317",
			endpoint:       "http://generic:4317",
			serviceName:    "ofisi",
			want:           TracerConfig{Endpoint: "collector:4317", ServiceName: "orstra"},
		},
		{
			name:        "explicit endpoint with service name from env",
			cfg:         TracerConfig{Endpoint: "collector:4317"},
			serviceName: "ofisi",
			want:        TracerConfig{Endpoint: "collector:4317", ServiceName: "ofisi"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(envTracesEndpoint, tt.tracesEndpoint)
			t.Setenv(envEndpoint, tt.endpoint)
			t.Setenv(envServiceName, tt.serviceName)

			if got := resolveFromEnv(tt.cfg); got != tt.want {
				t.Errorf("resolveFromEnv(%+v) = %+v, want %+v", tt.cfg, got, tt.want)
			}
		})
	}
}

func TestProviderConfigPreservesEndpointTransport(t *testing.T) {
	tests := []struct {
		name         string
		endpoint     string
		wantEndpoint string
		wantInsecure bool
	}{
		{
			name:         "bare host and port uses plaintext",
			endpoint:     "collector.example:4317",
			wantEndpoint: "collector.example:4317",
			wantInsecure: true,
		},
		{
			name:         "HTTP uses plaintext",
			endpoint:     "http://collector.example:4317",
			wantEndpoint: "collector.example:4317",
			wantInsecure: true,
		},
		{
			name:         "HTTP root slash is removed",
			endpoint:     "http://collector.example:4317/",
			wantEndpoint: "collector.example:4317",
			wantInsecure: true,
		},
		{
			name:         "HTTPS uses TLS",
			endpoint:     "https://collector.example:4317",
			wantEndpoint: "collector.example:4317",
		},
		{
			name:         "HTTPS preserves path query and fragment",
			endpoint:     "https://collector.example:4317/custom/path?key=value#fragment/",
			wantEndpoint: "collector.example:4317/custom/path?key=value#fragment/",
		},
		{
			name:         "HTTPS root slash is removed",
			endpoint:     "https://collector.example:4317/",
			wantEndpoint: "collector.example:4317",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := TracerConfig{
				Endpoint:    tt.endpoint,
				ServiceName: "test-service",
				Profile:     TelemetryProfileMinimal,
			}
			want := Config{
				Endpoint:    tt.wantEndpoint,
				ServiceName: cfg.ServiceName,
				Insecure:    tt.wantInsecure,
				Profile:     cfg.Profile,
			}

			if got := providerConfigFromTracerConfig(cfg); got != want {
				t.Errorf("providerConfigFromTracerConfig(%+v) = %+v, want %+v", cfg, got, want)
			}
		})
	}
}

func TestNewTracerFromConfigAppliesSelectedProfile(t *testing.T) {
	t.Run("minimal profile reaches provider config with TLS", func(t *testing.T) {
		t.Setenv(envTracesEndpoint, "http://env-traces:4317")
		t.Setenv(envEndpoint, "http://env-generic:4317")
		t.Setenv(envServiceName, "env-service")

		cfg := TracerConfig{
			Endpoint:    "https://collector.example:4317",
			ServiceName: "configured-service",
			Profile:     TelemetryProfileMinimal,
		}
		got := providerConfigFromTracerConfig(resolveFromEnv(cfg))
		want := Config{
			Endpoint:    "collector.example:4317",
			ServiceName: "configured-service",
			Insecure:    false,
			Profile:     TelemetryProfileMinimal,
		}

		if got != want {
			t.Errorf("providerConfigFromTracerConfig(resolveFromEnv(%+v)) = %+v, want %+v", cfg, got, want)
		}
	})

	t.Run("current profile keeps endpoint and service environment precedence", func(t *testing.T) {
		t.Setenv(envTracesEndpoint, "http://traces:4317")
		t.Setenv(envEndpoint, "http://generic:4317")
		t.Setenv(envServiceName, "env-service")

		got := providerConfigFromTracerConfig(resolveFromEnv(TracerConfig{}))
		want := Config{
			Endpoint:    "traces:4317",
			ServiceName: "env-service",
			Insecure:    true,
			Profile:     TelemetryProfileCurrent,
		}
		if got != want {
			t.Errorf("providerConfigFromTracerConfig(resolveFromEnv(TracerConfig{})) = %+v, want %+v", got, want)
		}
	})

	for _, endpoint := range []string{"", "http://collector:4317"} {
		name := "enabled export"
		if endpoint == "" {
			name = "disabled export"
		}
		t.Run("unsupported profile fails before "+name, func(t *testing.T) {
			t.Setenv(envTracesEndpoint, "")
			t.Setenv(envEndpoint, "")
			tracer, shutdown, err := NewTracerFromConfig(context.Background(), TracerConfig{
				Endpoint: endpoint,
				Profile:  TelemetryProfile("unsupported"),
			})

			if _, ok := tracer.(ports.NopTracer); !ok {
				t.Errorf("NewTracerFromConfig() tracer = %T, want ports.NopTracer", tracer)
			}
			if shutdown == nil {
				t.Fatal("NewTracerFromConfig() returned nil shutdown on error")
			}
			shutdown()
			if _, ok := err.(*UnsupportedTelemetryProfileError); !ok {
				t.Errorf("NewTracerFromConfig() error = %T, want *UnsupportedTelemetryProfileError", err)
			}
		})
	}

	for _, profile := range []TelemetryProfile{TelemetryProfileCurrent, TelemetryProfileMinimal} {
		t.Run("supported disabled export "+string(profile), func(t *testing.T) {
			t.Setenv(envTracesEndpoint, "")
			t.Setenv(envEndpoint, "")
			tracer, shutdown, err := NewTracerFromConfig(context.Background(), TracerConfig{Profile: profile})
			if err != nil {
				t.Fatalf("NewTracerFromConfig() error = %v", err)
			}
			if _, ok := tracer.(ports.NopTracer); !ok {
				t.Errorf("NewTracerFromConfig() tracer = %T, want ports.NopTracer", tracer)
			}
			if shutdown == nil {
				t.Fatal("NewTracerFromConfig() returned nil shutdown")
			}
			shutdown()
		})
	}
}
