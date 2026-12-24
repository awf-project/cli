package otel

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

type profileCaptureExporter struct {
	spans       []sdktrace.ReadOnlySpan
	exportErr   error
	shutdownErr error
}

func (e *profileCaptureExporter) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	e.spans = append(e.spans, spans...)
	return e.exportErr
}

func (e *profileCaptureExporter) Shutdown(context.Context) error {
	return e.shutdownErr
}

func spanAttributeMap(span sdktrace.ReadOnlySpan) map[string]attribute.Value {
	attrs := make(map[string]attribute.Value, len(span.Attributes()))
	for _, attr := range span.Attributes() {
		attrs[string(attr.Key)] = attr.Value
	}
	return attrs
}

func testSpanContext(traceByte, spanByte byte) oteltrace.SpanContext {
	var traceID oteltrace.TraceID
	var spanID oteltrace.SpanID
	traceID[len(traceID)-1] = traceByte
	spanID[len(spanID)-1] = spanByte
	return oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID: traceID,
		SpanID:  spanID,
	})
}

func minimalAllowedSpanNames() []string {
	return []string{
		"workflow.run",
		"parallel",
		"loop.for_each",
		"loop.while",
		"shell.execute",
		"plugin.rpc",
		"agent.call",
	}
}

func minimalAllowedAttributes() []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("workflow_id", "wf-opaque"),
		attribute.String("attempt_id", "attempt-opaque"),
		attribute.String("parent_attempt_id", "parent-opaque"),
		attribute.String("project_reference", "project-opaque"),
		attribute.String("workflow.outcome", "success"),
		attribute.String("step_occurrence_id", "step-opaque"),
		attribute.String("error.code", "execution_failed"),
		attribute.String("error.category", "execution"),
		attribute.String("step.name", "reviewed-step"),
		attribute.String("provider", "reviewed-provider"),
		attribute.String("model", "reviewed-model"),
		attribute.Int("workflow_attempt", 2),
		attribute.Int("attempt_ordinal", 3),
		attribute.Int("exit_code", 4),
		attribute.Int("tokens_input", 5),
		attribute.Int("tokens_output", 6),
		attribute.Int("tokens_cached_input", 7),
		attribute.Int("tokens_total", 8),
		attribute.Int("tokens_used", 9),
		attribute.Bool("tokens_estimated", true),
	}
}

func minimalDisallowedAttributes() []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Float64("unknown.float", 1.5),
		attribute.Bool("unknown.bool", true),
		attribute.Int64("unknown.int", 1),
		attribute.String("unknown.string", "confidential-value"),
		{Key: "unknown.bytes", Value: attribute.ByteSliceValue([]byte("confidential-value"))},
		attribute.StringSlice("unknown.strings", []string{"confidential-value"}),
		attribute.BoolSlice("unknown.bools", []bool{true}),
		attribute.Int64Slice("unknown.ints", []int64{1}),
		attribute.Float64Slice("unknown.floats", []float64{1.5}),
		{Key: "unknown.map", Value: attribute.MapValue(attribute.String("nested", "confidential-value"))},
		{Key: "unknown.slice", Value: attribute.SliceValue(attribute.StringValue("confidential-value"))},
		{Key: "unknown.invalid", Value: attribute.Value{}},
		attribute.Int("workflow_id", 10),
		attribute.String("tokens_input", "10"),
		attribute.String("tokens_estimated", "true"),
	}
}

func minimalAllowlistStubs(allowedNames []string, allowedAttributes, disallowedAttributes []attribute.KeyValue) []tracetest.SpanStub {
	stubs := make([]tracetest.SpanStub, 0, len(allowedNames)+3)
	for i, name := range allowedNames {
		attrs := append([]attribute.KeyValue{}, allowedAttributes...)
		attrs = append(attrs, disallowedAttributes...)
		stubs = append(stubs, tracetest.SpanStub{
			Name:                 name,
			SpanContext:          testSpanContext(1, byte(i+1)),
			StartTime:            time.Unix(100, 0),
			EndTime:              time.Unix(101, 0),
			Attributes:           attrs,
			Events:               []sdktrace.Event{{Name: "reviewed.event"}},
			Status:               sdktrace.Status{Code: codes.Error, Description: "confidential-status"},
			Resource:             resource.NewSchemaless(attribute.String("service.name", "configured-service"), attribute.String("host.name", "confidential-host")),
			InstrumentationScope: instrumentation.Scope{Name: "configured-scope", Version: "confidential-version", SchemaURL: "confidential-schema", Attributes: attribute.NewSet(attribute.String("scope.key", "confidential-value"))},
		})
	}
	for _, name := range []string{"step.dynamic", "loop.iteration.1", "tool.call.exec"} {
		stubs = append(stubs, tracetest.SpanStub{Name: name, Attributes: allowedAttributes})
	}
	return stubs
}

func snapshotsFor(stubs []tracetest.SpanStub) []sdktrace.ReadOnlySpan {
	spans := make([]sdktrace.ReadOnlySpan, 0, len(stubs))
	for i := range stubs {
		spans = append(spans, stubs[i].Snapshot())
	}
	return spans
}

func assertMinimalAllowlistProjection(t *testing.T, spans []sdktrace.ReadOnlySpan, allowedNames []string, allowedAttributes []attribute.KeyValue) {
	t.Helper()
	if len(spans) != len(allowedNames) {
		t.Fatal("minimal exporter span-name allowlist mismatch")
	}
	wantValues := make(map[string]attribute.Value, len(allowedAttributes))
	for _, attr := range allowedAttributes {
		wantValues[string(attr.Key)] = attr.Value
	}
	for i, span := range spans {
		assertMinimalAllowlistSpan(t, span, allowedNames[i], wantValues)
	}
}

func assertMinimalAllowlistSpan(t *testing.T, span sdktrace.ReadOnlySpan, wantName string, wantValues map[string]attribute.Value) {
	t.Helper()
	if span.Name() != wantName {
		t.Fatal("minimal exporter changed allowed span name")
	}
	resourceAttrs := span.Resource().Attributes()
	if len(resourceAttrs) != 1 || string(resourceAttrs[0].Key) != "service.name" || resourceAttrs[0].Value.AsString() != "awf" {
		t.Fatal("minimal exporter resource allowlist mismatch")
	}
	scope := span.InstrumentationScope()
	if scope.Name != "awf" || scope.Version != "" || scope.SchemaURL != "" || scope.Attributes.Len() != 0 {
		t.Fatal("minimal exporter scope allowlist mismatch")
	}
	attrs := spanAttributeMap(span)
	if len(attrs) != len(wantValues) {
		t.Fatal("minimal exporter attribute-key allowlist mismatch")
	}
	for key, wantValue := range wantValues {
		got, ok := attrs[key]
		if !ok || got.Type() != wantValue.Type() || !reflect.DeepEqual(got, wantValue) {
			t.Fatal("minimal exporter attribute-type allowlist mismatch")
		}
	}
	if len(span.Events()) != 0 || len(span.Links()) != 0 {
		t.Fatal("minimal exporter retained events or links")
	}
	if span.Status().Code != codes.Unset || span.Status().Description != "" {
		t.Fatal("minimal exporter retained unsafe status")
	}
}

func assertMinimalProviderProjection(t *testing.T) {
	t.Helper()
	wiredCapture := &profileCaptureExporter{}
	provider := newProviderWithProfileExporter(wiredCapture, "configured-service", TelemetryProfileMinimal)
	_, span := provider.Start(context.Background(), "workflow.run")
	span.SetAttribute("workflow_id", "wired-opaque")
	span.End()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := provider.Shutdown(shutdownCtx); err != nil {
		t.Fatal("minimal provider shutdown failed")
	}
	if len(wiredCapture.spans) != 1 || wiredCapture.spans[0].Resource().Len() != 1 || wiredCapture.spans[0].Resource().Attributes()[0].Value.AsString() != "awf" {
		t.Fatal("minimal provider did not apply export projection")
	}
}

func TestMinimalExportProfileAllowsOnlySafeWorkflowTelemetry(t *testing.T) {
	allowedNames := minimalAllowedSpanNames()
	allowedAttributes := minimalAllowedAttributes()
	stubs := minimalAllowlistStubs(allowedNames, allowedAttributes, minimalDisallowedAttributes())
	capture := &profileCaptureExporter{}
	exporter := newMinimalProfileExporter(capture)
	spans := snapshotsFor(stubs)
	if err := exporter.ExportSpans(context.Background(), spans); err != nil {
		t.Fatal("minimal exporter rejected safe batch")
	}
	assertMinimalAllowlistProjection(t, capture.spans, allowedNames, allowedAttributes)
	assertMinimalProviderProjection(t)
}

type terminalOutcomeCase struct {
	outcome   string
	status    sdktrace.Status
	errorCode string
}

func minimalTerminalOutcomeCases() []terminalOutcomeCase {
	return []terminalOutcomeCase{
		{outcome: "success", status: sdktrace.Status{Code: codes.Ok, Description: "confidential-status"}},
		{outcome: "failure", status: sdktrace.Status{Code: codes.Error, Description: "confidential-status"}, errorCode: "execution_failed"},
		{outcome: "cancellation", status: sdktrace.Status{Code: codes.Error, Description: "confidential-status"}},
	}
}

func minimalTerminalOutcomeSpans(cases []terminalOutcomeCase) []sdktrace.ReadOnlySpan {
	start := time.Unix(200, 300)
	parent := testSpanContext(9, 9)
	spans := make([]sdktrace.ReadOnlySpan, 0, len(cases))
	for i, tc := range cases {
		attrs := []attribute.KeyValue{
			attribute.String("workflow_id", "workflow-opaque"),
			attribute.String("attempt_id", "attempt-opaque"),
			attribute.String("parent_attempt_id", "parent-opaque"),
			attribute.String("project_reference", "project-opaque"),
			attribute.String("workflow.outcome", tc.outcome),
		}
		if tc.errorCode != "" {
			attrs = append(attrs, attribute.String("error.code", tc.errorCode), attribute.String("error.category", "execution"))
		}
		spans = append(spans, tracetest.SpanStub{
			Name:        "workflow.run",
			SpanContext: testSpanContext(7, byte(i+1)),
			Parent:      parent,
			StartTime:   start.Add(time.Duration(i) * time.Second),
			EndTime:     start.Add(time.Duration(i+1) * time.Second),
			Attributes:  attrs,
			Status:      tc.status,
		}.Snapshot())
	}
	return spans
}

func assertMinimalTerminalProjection(t *testing.T, projected, source sdktrace.ReadOnlySpan, tc terminalOutcomeCase) {
	t.Helper()
	if !projected.SpanContext().Equal(source.SpanContext()) || !projected.Parent().Equal(source.Parent()) {
		t.Fatal("terminal projection changed trace relationships")
	}
	if !projected.StartTime().Equal(source.StartTime()) || !projected.EndTime().Equal(source.EndTime()) || projected.EndTime().Before(projected.StartTime()) {
		t.Fatal("terminal projection changed timestamps")
	}
	attrs := spanAttributeMap(projected)
	for key, want := range map[string]string{
		"workflow_id":       "workflow-opaque",
		"attempt_id":        "attempt-opaque",
		"parent_attempt_id": "parent-opaque",
		"project_reference": "project-opaque",
		"workflow.outcome":  tc.outcome,
	} {
		got, ok := attrs[key]
		if !ok || got.AsString() != want {
			t.Fatal("terminal projection dropped safe correlation")
		}
	}
	wantStatus := codes.Unset
	if tc.outcome == "failure" {
		wantStatus = codes.Error
		assertMinimalFailureClassification(t, attrs, tc.errorCode)
	}
	if projected.Status().Code != wantStatus || projected.Status().Description != "" {
		t.Fatal("terminal projection status mismatch")
	}
}

func assertMinimalFailureClassification(t *testing.T, attrs map[string]attribute.Value, errorCode string) {
	t.Helper()
	if got, ok := attrs["error.code"]; !ok || got.AsString() != errorCode {
		t.Fatal("terminal projection dropped safe failure code")
	}
	if got, ok := attrs["error.category"]; !ok || got.AsString() != "execution" {
		t.Fatal("terminal projection dropped safe failure category")
	}
}

func TestMinimalExportProfilePreservesSafeTerminalOutcomes(t *testing.T) {
	cases := minimalTerminalOutcomeCases()
	spans := minimalTerminalOutcomeSpans(cases)

	capture := &profileCaptureExporter{}
	if err := newMinimalProfileExporter(capture).ExportSpans(context.Background(), spans); err != nil {
		t.Fatal("terminal projection export failed")
	}
	if len(capture.spans) != len(cases) {
		t.Fatal("terminal projection span count mismatch")
	}
	for i, projected := range capture.spans {
		assertMinimalTerminalProjection(t, projected, spans[i], cases[i])
	}
}

func TestMinimalExportProfileDropsRawErrorsAndUnknownFields(t *testing.T) {
	rawMarker := "PRIVATE_RAW_VALUE_CANARY"
	spans := []sdktrace.ReadOnlySpan{
		tracetest.SpanStub{
			Name: "workflow.run",
			Attributes: []attribute.KeyValue{
				attribute.String("workflow_id", ""),
				attribute.String("attempt_id", "   "),
				attribute.String("error.message", rawMarker),
				attribute.String("error.detail", rawMarker),
				attribute.String("workflowId", rawMarker),
				attribute.String("user", rawMarker),
				attribute.String("command", rawMarker),
				attribute.String("arguments", rawMarker),
				attribute.String("input", rawMarker),
				attribute.String("environment", rawMarker),
				attribute.String("prompt", rawMarker),
				attribute.String("completion", rawMarker),
				attribute.String("output", rawMarker),
				attribute.String("api_key", rawMarker),
				attribute.String("new.future.key", rawMarker),
			},
			Events: []sdktrace.Event{{Name: "exception", Attributes: []attribute.KeyValue{attribute.String("exception.message", rawMarker)}}},
			Status: sdktrace.Status{Code: codes.Error, Description: rawMarker},
		}.Snapshot(),
		tracetest.SpanStub{Name: "step." + rawMarker, Attributes: []attribute.KeyValue{attribute.String("workflow_id", rawMarker)}}.Snapshot(),
		tracetest.SpanStub{Name: "tool.call." + rawMarker, Attributes: []attribute.KeyValue{attribute.String("workflow_id", rawMarker)}}.Snapshot(),
	}

	capture := &profileCaptureExporter{}
	exporter := newMinimalProfileExporter(capture)
	if err := exporter.ExportSpans(context.Background(), spans); err != nil {
		t.Fatal("safe-drop export failed")
	}
	if err := exporter.Shutdown(context.Background()); err != nil {
		t.Fatal("safe-drop shutdown failed")
	}
	if len(capture.spans) != 1 {
		t.Fatal("safe-drop span-name filtering mismatch")
	}
	if len(capture.spans[0].Attributes()) != 0 || len(capture.spans[0].Events()) != 0 || capture.spans[0].Status().Description != "" {
		t.Fatal("safe-drop retained confidential fields")
	}

	cause := errors.New(rawMarker)
	failing := &profileCaptureExporter{exportErr: cause, shutdownErr: cause}
	lifetime, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard := shutdownSpanExporter{SpanExporter: failing, lifetime: lifetime}
	if err := guard.ExportSpans(context.Background(), nil); err == nil || err.Error() != "export spans: external operation failed" || !errors.Is(err, cause) || strings.Contains(err.Error(), rawMarker) {
		t.Fatal("export lifecycle error contract mismatch")
	}
	if err := guard.Shutdown(context.Background()); err == nil || err.Error() != "shutdown exporter: external operation failed" || !errors.Is(err, cause) || strings.Contains(err.Error(), rawMarker) {
		t.Fatal("exporter shutdown error contract mismatch")
	}

	providerExporter := &profileCaptureExporter{exportErr: cause, shutdownErr: cause}
	provider := newProviderWithProfileExporter(providerExporter, "configured-service", TelemetryProfileMinimal)
	_, span := provider.Start(context.Background(), "workflow.run")
	span.End()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), time.Second)
	defer shutdownCancel()
	err := provider.Shutdown(shutdownCtx)
	if err == nil || err.Error() != "shutdown tracer provider: external operation failed" || !errors.Is(err, cause) || strings.Contains(err.Error(), rawMarker) {
		t.Fatal("provider shutdown error contract mismatch")
	}

	deadlineGuard := shutdownSpanExporter{SpanExporter: &profileCaptureExporter{exportErr: context.DeadlineExceeded}, lifetime: lifetime}
	if err := deadlineGuard.ExportSpans(context.Background(), nil); err == nil || err.Error() != "export spans: context deadline exceeded" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("deadline lifecycle error contract mismatch")
	}
}

func TestMinimalExportProfileDoesNotMutateSourceSpans(t *testing.T) {
	retained := attribute.String("workflow_id", "workflow-opaque")
	nested := attribute.StringSlice("unknown.nested", []string{"confidential-value"})
	sourceAttrs := []attribute.KeyValue{retained, nested}
	sourceEvents := []sdktrace.Event{{Name: "exception", Attributes: []attribute.KeyValue{attribute.String("exception.message", "confidential-value")}}}
	sourceLinks := []sdktrace.Link{{SpanContext: testSpanContext(4, 4), Attributes: []attribute.KeyValue{attribute.String("link.detail", "confidential-value")}}}
	source := tracetest.SpanStub{
		Name:       "workflow.run",
		Attributes: sourceAttrs,
		Events:     sourceEvents,
		Links:      sourceLinks,
		Resource:   resource.NewSchemaless(attribute.String("service.name", "configured-service"), attribute.String("host.name", "confidential-host")),
		InstrumentationScope: instrumentation.Scope{
			Name:       "configured-scope",
			Version:    "confidential-version",
			SchemaURL:  "confidential-schema",
			Attributes: attribute.NewSet(attribute.String("scope.detail", "confidential-value")),
		},
	}.Snapshot()

	capture := &profileCaptureExporter{}
	if err := newMinimalProfileExporter(capture).ExportSpans(context.Background(), []sdktrace.ReadOnlySpan{source}); err != nil {
		t.Fatal("immutable projection export failed")
	}
	if len(capture.spans) != 1 {
		t.Fatal("immutable projection span count mismatch")
	}
	projected := capture.spans[0]
	if len(source.Attributes()) != 2 || len(source.Events()) != 1 || len(source.Links()) != 1 {
		t.Fatal("projection mutated source before return")
	}

	if len(projected.Attributes()) != 1 {
		t.Fatal("projection retained wrong attribute count")
	}

	source.Attributes()[0] = attribute.String("workflow_id", "source-mutation")
	source.Events()[0].Name = "source-mutation"
	source.Links()[0].Attributes[0] = attribute.String("link.detail", "source-mutation")
	if len(projected.Events()) != 0 || len(projected.Links()) != 0 {
		t.Fatal("source mutation reached discarded projection data")
	}
	if projected.Attributes()[0].Value.AsString() != "workflow-opaque" {
		t.Fatal("source attribute mutation reached projection")
	}

	projected.Attributes()[0] = attribute.String("workflow_id", "projected-mutation")
	if source.Attributes()[0].Value.AsString() != "source-mutation" {
		t.Fatal("projected attribute mutation reached source")
	}
	if projected.Resource() == source.Resource() || projected.Resource().Len() != 1 || projected.Resource().Attributes()[0].Value.AsString() != "awf" {
		t.Fatal("projection reused source resource")
	}
	projectedScope := projected.InstrumentationScope()
	if projectedScope.Name != "awf" || projectedScope.Version != "" || projectedScope.SchemaURL != "" || projectedScope.Attributes.Len() != 0 {
		t.Fatal("projection reused source scope")
	}
	serviceName, ok := source.Resource().Set().Value("service.name")
	if !ok || serviceName.AsString() != "configured-service" {
		t.Fatal("projection changed source resource identity")
	}
	if source.InstrumentationScope().Name != "configured-scope" {
		t.Fatal("projection changed source scope identity")
	}
}
