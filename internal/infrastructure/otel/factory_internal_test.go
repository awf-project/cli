package otel

import "testing"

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
