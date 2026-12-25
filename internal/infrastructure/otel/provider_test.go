package otel

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

type providerTransportCollector struct {
	collectorpb.UnimplementedTraceServiceServer
	exports chan *collectorpb.ExportTraceServiceRequest
}

func (c *providerTransportCollector) Export(
	ctx context.Context,
	request *collectorpb.ExportTraceServiceRequest,
) (*collectorpb.ExportTraceServiceResponse, error) {
	select {
	case c.exports <- request:
		return &collectorpb.ExportTraceServiceResponse{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func newProviderTransportCollector(
	t *testing.T,
	serverOptions ...grpc.ServerOption,
) (*providerTransportCollector, string) {
	t.Helper()
	var listenerConfig net.ListenConfig
	listener, err := listenerConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("failed to listen for test telemetry")
	}
	collector := &providerTransportCollector{
		exports: make(chan *collectorpb.ExportTraceServiceRequest, 1),
	}
	server := grpc.NewServer(serverOptions...)
	collectorpb.RegisterTraceServiceServer(server, collector)
	go func() {
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})
	return collector, listener.Addr().String()
}

func newProviderTransportTLS(t *testing.T) (credentials.TransportCredentials, string) {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal("failed to generate test TLS key")
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		IsCA:         true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal("failed to create test TLS certificate")
	}
	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	privateKeyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
	})
	certificate, err := tls.X509KeyPair(certificatePEM, privateKeyPEM)
	if err != nil {
		t.Fatal("failed to load test TLS certificate")
	}
	certificatePath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(certificatePath, certificatePEM, 0o600); err != nil {
		t.Fatal("failed to write test TLS certificate")
	}
	return credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12,
	}), certificatePath
}

func exportRequestHasSpan(request *collectorpb.ExportTraceServiceRequest, spanName string) bool {
	for _, resourceSpans := range request.GetResourceSpans() {
		for _, scopeSpans := range resourceSpans.GetScopeSpans() {
			for _, span := range scopeSpans.GetSpans() {
				if span.GetName() == spanName {
					return true
				}
			}
		}
	}
	return false
}

func awaitExportedSpan(
	t *testing.T,
	exports <-chan *collectorpb.ExportTraceServiceRequest,
	spanName string,
) {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		select {
		case request := <-exports:
			if exportRequestHasSpan(request, spanName) {
				return
			}
		case <-deadline:
			t.Fatal("configured telemetry receiver did not receive span")
		}
	}
}

func assertNoExportedSpan(
	t *testing.T,
	exports <-chan *collectorpb.ExportTraceServiceRequest,
	spanName string,
) {
	t.Helper()
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case request := <-exports:
			if exportRequestHasSpan(request, spanName) {
				t.Fatal("losing telemetry receiver received span")
			}
		case <-deadline:
			return
		}
	}
}

type blockedSpanExporter struct {
	mu           sync.Mutex
	started      chan struct{}
	finished     chan struct{}
	startedOnce  sync.Once
	finishedOnce sync.Once
	deadline     time.Time
	hasDeadline  bool
}

func newBlockedSpanExporter() *blockedSpanExporter {
	return &blockedSpanExporter{
		started:  make(chan struct{}),
		finished: make(chan struct{}),
	}
}

func (e *blockedSpanExporter) ExportSpans(ctx context.Context, _ []sdktrace.ReadOnlySpan) error {
	e.mu.Lock()
	e.deadline, e.hasDeadline = ctx.Deadline()
	e.mu.Unlock()
	e.startedOnce.Do(func() { close(e.started) })
	<-ctx.Done()
	e.finishedOnce.Do(func() { close(e.finished) })
	return ctx.Err()
}

func (e *blockedSpanExporter) Shutdown(context.Context) error { return nil }

func (e *blockedSpanExporter) cleanupContext() (time.Time, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.deadline, e.hasDeadline
}

type cooperativeSpanExporter struct {
	exported   chan []sdktrace.Status
	shutdown   chan struct{}
	exportOnce sync.Once
	stopOnce   sync.Once
}

func newCooperativeSpanExporter() *cooperativeSpanExporter {
	return &cooperativeSpanExporter{
		exported: make(chan []sdktrace.Status, 1),
		shutdown: make(chan struct{}),
	}
}

func (e *cooperativeSpanExporter) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	e.exportOnce.Do(func() {
		statuses := make([]sdktrace.Status, len(spans))
		for i, span := range spans {
			statuses[i] = span.Status()
		}
		e.exported <- statuses
	})
	return nil
}

func (e *cooperativeSpanExporter) Shutdown(context.Context) error {
	e.stopOnce.Do(func() { close(e.shutdown) })
	return nil
}

// TestNewTracerProvider_ExporterIsOTLPGRPC validates that the provider
// initialises an OTLP gRPC exporter (tp.exporter must be non-nil).
func TestNewTracerProvider_ExporterIsOTLPGRPC(t *testing.T) {
	cfg := Config{
		Endpoint:    "localhost:4317",
		ServiceName: "test-service",
		Insecure:    true,
	}

	tp, err := NewTracerProvider(context.Background(), cfg)
	require.NoError(t, err)
	require.NotNil(t, tp)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tp.Shutdown(ctx)
	})

	assert.NotNil(t, tp.exporter, "TracerProvider must initialise an OTLP gRPC exporter (otlptracegrpc)")
	assert.NotNil(t, tp.provider, "TracerProvider must initialise an SDK tracer provider wired to the exporter")
}

func TestNewTracerProviderUsesConfiguredEndpointTransport(t *testing.T) {
	tests := []struct {
		name             string
		configuredScheme string
		endpointSuffix   string
		insecure         bool
		spanName         string
	}{
		{
			name:             "HTTPS_overrides_HTTP_environment_transport",
			configuredScheme: "https",
			insecure:         false,
			spanName:         "configured-https-transport",
		},
		{
			name:             "HTTPS_with_path_query_and_fragment_uses_configured_host",
			configuredScheme: "https",
			endpointSuffix:   "/custom/path?key=value#fragment",
			spanName:         "configured-https-with-path",
		},
		{
			name:             "HTTP_overrides_HTTPS_environment_transport",
			configuredScheme: "http",
			insecure:         true,
			spanName:         "configured-http-transport",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tlsCredentials, certificatePath := newProviderTransportTLS(t)
			plaintextCollector, plaintextEndpoint := newProviderTransportCollector(t)
			tlsCollector, tlsEndpoint := newProviderTransportCollector(
				t,
				grpc.Creds(tlsCredentials),
			)

			configuredEndpoint := plaintextEndpoint
			configuredCollector := plaintextCollector
			losingEndpoint := tlsEndpoint
			losingCollector := tlsCollector
			losingScheme := "https"
			trustedCertificate := ""
			if tt.configuredScheme == "https" {
				configuredEndpoint = tlsEndpoint
				configuredCollector = tlsCollector
				losingEndpoint = plaintextEndpoint
				losingCollector = plaintextCollector
				losingScheme = "http"
				trustedCertificate = certificatePath
			}

			losingURL := (&url.URL{Scheme: losingScheme, Host: losingEndpoint}).String()
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", losingURL)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", losingURL)
			t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", trustedCertificate)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE", "")

			provider, err := NewTracerProvider(context.Background(), Config{
				Endpoint:    configuredEndpoint + tt.endpointSuffix,
				ServiceName: "transport-test",
				Insecure:    tt.insecure,
			})
			require.NoError(t, err)
			require.NotNil(t, provider)
			_, span := provider.Start(context.Background(), tt.spanName)
			span.End()

			shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			require.NoError(t, provider.Shutdown(shutdownCtx))
			awaitExportedSpan(t, configuredCollector.exports, tt.spanName)
			assertNoExportedSpan(t, losingCollector.exports, tt.spanName)
		})
	}
}

// TestNewTracerProvider_WithEmptyServiceName_ReturnsError validates that an
// empty ServiceName is rejected at construction time.
func TestNewTracerProvider_WithEmptyServiceName_ReturnsError(t *testing.T) {
	cfg := Config{
		Endpoint:    "localhost:4317",
		ServiceName: "",
		Insecure:    true,
	}

	tp, err := NewTracerProvider(context.Background(), cfg)
	require.Error(t, err)
	assert.Nil(t, tp)
	assert.EqualError(t, err, "service name is required")
}

func TestNewTracerProviderRejectsUnsupportedProfile(t *testing.T) {
	exporterCreated := false
	previousExporterFactory := newOTLPGRPCExporter
	newOTLPGRPCExporter = func(context.Context, ...otlptracegrpc.Option) (*otlptrace.Exporter, error) {
		exporterCreated = true
		return nil, errors.New("exporter creation must not run")
	}
	t.Cleanup(func() {
		newOTLPGRPCExporter = previousExporterFactory
	})

	tp, err := NewTracerProvider(context.Background(), Config{
		Endpoint:    "confidential-endpoint",
		ServiceName: "",
		Insecure:    true,
		Profile:     TelemetryProfile("unsupported"),
	})

	if tp != nil {
		t.Fatal("unsupported profile initialized provider")
	}
	var profileErr *UnsupportedTelemetryProfileError
	if !errors.As(err, &profileErr) {
		t.Fatal("unsupported profile returned wrong error type")
	}
	if err.Error() != "invalid telemetry profile (valid: minimal)" {
		t.Fatal("unsupported profile returned wrong error message")
	}
	if exporterCreated {
		t.Fatal("unsupported profile attempted exporter creation")
	}
}

func TestNewTracerProvider_RedactsExporterError(t *testing.T) {
	const canary = "https://confidential.example/tenant-secret"
	cause := errors.New("exporter rejected " + canary)
	previousExporterFactory := newOTLPGRPCExporter
	newOTLPGRPCExporter = func(context.Context, ...otlptracegrpc.Option) (*otlptrace.Exporter, error) {
		return nil, cause
	}
	t.Cleanup(func() {
		newOTLPGRPCExporter = previousExporterFactory
	})

	provider, err := NewTracerProvider(context.Background(), Config{
		Endpoint:    "confidential-endpoint",
		ServiceName: "test-service",
		Insecure:    true,
	})

	assert.Nil(t, provider)
	require.Error(t, err)
	assert.ErrorIs(t, err, cause)
	assert.EqualError(t, err, "create otlp grpc exporter: external operation failed")
	assert.NotContains(t, err.Error(), canary)
}

func TestNewTracerProvider_WithTerminatedContext_ReturnsError(t *testing.T) {
	tests := []struct {
		name    string
		context func(t *testing.T) context.Context
		want    error
	}{
		{
			name: "cancelled",
			context: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			want: context.Canceled,
		},
		{
			name: "deadline exceeded",
			context: func(t *testing.T) context.Context {
				t.Helper()
				ctx, cancel := context.WithDeadline(context.Background(), time.Unix(1, 0))
				t.Cleanup(cancel)
				return ctx
			},
			want: context.DeadlineExceeded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tp, err := NewTracerProvider(tt.context(t), Config{
				Endpoint:    "confidential-endpoint",
				ServiceName: "test-service",
				Insecure:    true,
			})
			if tp != nil {
				t.Fatal("terminated context initialized provider")
			}
			if !errors.Is(err, tt.want) {
				t.Fatal("terminated context lost sentinel identity")
			}
			if err.Error() != "otel provider: "+tt.want.Error() {
				t.Fatal("terminated context returned unsafe error text")
			}
		})
	}
}

// TestTracerProvider_Shutdown_WithExpiredContext_ReturnsDeadlineExceeded
// validates that Shutdown propagates context deadline exceeded.
func TestTracerProvider_Shutdown_WithExpiredContext_ReturnsDeadlineExceeded(t *testing.T) {
	cfg := Config{
		Endpoint:    "localhost:4317",
		ServiceName: "test-service",
		Insecure:    true,
	}

	tp, err := NewTracerProvider(context.Background(), cfg)
	require.NoError(t, err)
	require.NotNil(t, tp)

	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)

	err = tp.Shutdown(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.EqualError(t, err, "shutdown tracer provider: context deadline exceeded")
}

func TestTracerProvider_ImplementsTracer(t *testing.T) {
	var _ ports.Tracer = (*TracerProvider)(nil)
}

func TestNewTracerProvider_WithValidInsecureConfig_ReturnsProvider(t *testing.T) {
	cfg := Config{
		Endpoint:    "localhost:4317",
		ServiceName: "test-service",
		Insecure:    true,
	}

	tp, err := NewTracerProvider(context.Background(), cfg)
	require.NoError(t, err)
	require.NotNil(t, tp)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tp.Shutdown(ctx)
	})
}

func TestTracerProvider_Start_ReturnsContextAndSpan(t *testing.T) {
	cfg := Config{
		Endpoint:    "localhost:4317",
		ServiceName: "test-service",
		Insecure:    true,
	}

	tp, err := NewTracerProvider(context.Background(), cfg)
	require.NoError(t, err)
	require.NotNil(t, tp)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tp.Shutdown(ctx)
	})

	newCtx, span := tp.Start(context.Background(), "test-operation")

	assert.NotNil(t, newCtx)
	require.NotNil(t, span)
	span.End()
}

func TestTracerProvider_Start_SpanIsRealOTelSpan(t *testing.T) {
	cfg := Config{
		Endpoint:    "localhost:4317",
		ServiceName: "test-service",
		Insecure:    true,
	}

	tp, err := NewTracerProvider(context.Background(), cfg)
	require.NoError(t, err)
	require.NotNil(t, tp)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tp.Shutdown(ctx)
	})

	_, span := tp.Start(context.Background(), "test-operation")
	defer span.End()

	_, isNop := span.(ports.NopSpan)
	assert.False(t, isNop, "Start must return a real OTel span, not a NopSpan")
}

func TestTracerProvider_Shutdown_CompletesWithinTimeout(t *testing.T) {
	t.Run("cooperative exporter completes cleanup", func(t *testing.T) {
		exporter := newCooperativeSpanExporter()
		sdkProvider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter))
		tp := &TracerProvider{
			provider: sdkProvider,
			tracer:   sdkProvider.Tracer("shutdown-success-test"),
		}
		_, span := tp.Start(context.Background(), "shutdown-success")
		span.End()

		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, tp.Shutdown(shutdownCtx))
		select {
		case <-exporter.exported:
		case <-time.After(time.Second):
			t.Fatal("shutdown did not flush completed spans")
		}
		select {
		case <-exporter.shutdown:
		case <-time.After(time.Second):
			t.Fatal("shutdown did not complete exporter cleanup")
		}
	})

	t.Run("blocked exporter inherits deadline and finishes before return", func(t *testing.T) {
		exporter := newBlockedSpanExporter()
		sdkProvider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter))
		tp := &TracerProvider{
			provider: sdkProvider,
			tracer:   sdkProvider.Tracer("shutdown-deadline-test"),
		}

		_, span := tp.Start(context.Background(), "shutdown-deadline")
		span.End()

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		shutdownDeadline, ok := shutdownCtx.Deadline()
		require.True(t, ok)

		shutdownResult := make(chan error, 1)
		go func() {
			shutdownResult <- tp.Shutdown(shutdownCtx)
		}()

		select {
		case <-exporter.started:
		case <-time.After(time.Second):
			t.Fatal("shutdown did not start exporter cleanup")
		}

		select {
		case err := <-shutdownResult:
			assert.ErrorIs(t, err, context.DeadlineExceeded)
			assert.EqualError(t, err, "shutdown tracer provider: context deadline exceeded")
		case <-time.After(time.Second):
			t.Fatal("shutdown did not honor its context deadline")
		}

		cleanupDeadline, hasDeadline := exporter.cleanupContext()
		assert.True(t, hasDeadline, "exporter cleanup context must retain a deadline")
		assert.False(t, cleanupDeadline.After(shutdownDeadline), "exporter cleanup must not outlive shutdown deadline")
		select {
		case <-exporter.finished:
		default:
			t.Fatal("shutdown returned before blocked exporter work finished")
		}
	})
}

// newTestProvider is a shared helper that creates a TracerProvider for
// spanAdapter tests and registers its Shutdown in t.Cleanup.
func newTestProvider(t *testing.T) *TracerProvider {
	t.Helper()

	cfg := Config{
		Endpoint:    "localhost:4317",
		ServiceName: "test-service",
		Insecure:    true,
	}

	tp, err := NewTracerProvider(context.Background(), cfg)
	require.NoError(t, err)
	require.NotNil(t, tp)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tp.Shutdown(ctx)
	})

	return tp
}

// TestSpanAdapter_End verifies that calling End on a spanAdapter does not panic.
func TestSpanAdapter_End(t *testing.T) {
	tp := newTestProvider(t)

	_, span := tp.Start(context.Background(), "test-end")
	assert.NotPanics(t, func() {
		span.End()
	})
}

// TestSpanAdapter_SetAttribute verifies that SetAttribute does not panic for
// several representative value types (string, int, float64, bool).
func TestSpanAdapter_SetAttribute(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value any
	}{
		{
			name:  "string value",
			key:   "attr.string",
			value: "hello",
		},
		{
			name:  "int value",
			key:   "attr.int",
			value: 42,
		},
		{
			name:  "float64 value",
			key:   "attr.float64",
			value: 3.14,
		},
		{
			name:  "bool value",
			key:   "attr.bool",
			value: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tp := newTestProvider(t)
			_, span := tp.Start(context.Background(), "test-set-attribute")
			defer span.End()

			assert.NotPanics(t, func() {
				span.SetAttribute(tt.key, tt.value)
			})
		})
	}
}

// TestSpanAdapter_RecordError verifies that RecordError does not panic when
// called with a real error or with nil.
func TestSpanAdapter_RecordError(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{
			name: "with real error",
			err:  errors.New("something went wrong"),
		},
		{
			name: "with nil error",
			err:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tp := newTestProvider(t)
			_, span := tp.Start(context.Background(), "test-record-error")
			defer span.End()

			assert.NotPanics(t, func() {
				span.RecordError(tt.err)
			})
		})
	}
}

func TestSpanAdapterSetsErrorStatus(t *testing.T) {
	exporter := newCooperativeSpanExporter()
	provider := newProviderWithExporter(exporter, "error-status-test")

	_, span := provider.Start(context.Background(), "workflow.run")
	span.RecordError(errors.New("confidentiality-canary provider command input"))
	span.SetErrorStatus()
	span.End()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, provider.Shutdown(ctx))

	exportedStatuses := <-exporter.exported
	require.Len(t, exportedStatuses, 1)
	assert.Equal(t, codes.Error, exportedStatuses[0].Code)
	assert.Equal(t, "", exportedStatuses[0].Description)
}

// TestSpanAdapter_AddEvent verifies that AddEvent does not panic when called
// with a valid event name.
func TestSpanAdapter_AddEvent(t *testing.T) {
	tp := newTestProvider(t)

	_, span := tp.Start(context.Background(), "test-add-event")
	defer span.End()

	assert.NotPanics(t, func() {
		span.AddEvent("cache.miss")
	})
}

// TestSpanAdapter_ImplementsPortsSpan is a compile-time guard that ensures
// spanAdapter satisfies the ports.Span interface contract.
func TestSpanAdapter_ImplementsPortsSpan(t *testing.T) {
	var _ ports.Span = spanAdapter{}
}

func TestTracerProvider_Shutdown_CancelsAlreadyRunningBackgroundExport(t *testing.T) {
	exporter := newBlockedSpanExporter()
	provider := newProviderWithExporter(exporter, "background-export", sdktrace.WithBatchTimeout(time.Millisecond))
	_, span := provider.Start(context.Background(), "pending-export")
	span.End()
	select {
	case <-exporter.started:
	case <-time.After(time.Second):
		t.Fatal("background export did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := provider.Shutdown(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualError(t, err, "shutdown tracer provider: context deadline exceeded")
	select {
	case <-exporter.finished:
	default:
		t.Fatal("background export outlived shutdown")
	}
}
