package otel

import (
	"context"
	"fmt"
	"strings"

	"github.com/awf-project/cli/pkg/httpx"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

var minimalSpanNames = map[string]struct{}{
	"workflow.run":  {},
	"parallel":      {},
	"loop.for_each": {},
	"loop.while":    {},
	"shell.execute": {},
	"plugin.rpc":    {},
	"agent.call":    {},
}

var minimalStringAttributes = map[attribute.Key]struct{}{
	"workflow_id":        {},
	"attempt_id":         {},
	"parent_attempt_id":  {},
	"project_reference":  {},
	"workflow.outcome":   {},
	"step_occurrence_id": {},
	"error.code":         {},
	"error.category":     {},
	"step.name":          {},
	"provider":           {},
	"model":              {},
}

var minimalIntAttributes = map[attribute.Key]struct{}{
	"workflow_attempt":    {},
	"attempt_ordinal":     {},
	"exit_code":           {},
	"tokens_input":        {},
	"tokens_output":       {},
	"tokens_cached_input": {},
	"tokens_total":        {},
	"tokens_used":         {},
}

var minimalBoolAttributes = map[attribute.Key]struct{}{
	"tokens_estimated": {},
}

type minimalProfileExporter struct {
	exporter sdktrace.SpanExporter
}

func newMinimalProfileExporter(exporter sdktrace.SpanExporter) sdktrace.SpanExporter {
	return minimalProfileExporter{exporter: exporter}
}

func (e minimalProfileExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	projected := make([]sdktrace.ReadOnlySpan, 0, len(spans))
	for _, span := range spans {
		if _, ok := minimalSpanNames[span.Name()]; !ok {
			continue
		}
		projected = append(projected, newMinimalReadOnlySpan(span))
	}
	if err := e.exporter.ExportSpans(ctx, projected); err != nil {
		return fmt.Errorf("export minimal profile spans: %w", httpx.RedactError(err))
	}
	return nil
}

func (e minimalProfileExporter) Shutdown(ctx context.Context) error {
	if err := e.exporter.Shutdown(ctx); err != nil {
		return fmt.Errorf("shutdown minimal profile exporter: %w", httpx.RedactError(err))
	}
	return nil
}

type minimalReadOnlySpan struct {
	sdktrace.ReadOnlySpan
	attributes []attribute.KeyValue
	resource   *resource.Resource
	scope      instrumentation.Scope
	status     sdktrace.Status
}

func newMinimalReadOnlySpan(source sdktrace.ReadOnlySpan) sdktrace.ReadOnlySpan {
	attributes := minimalAttributes(source.Attributes())
	status := sdktrace.Status{}
	if minimalWorkflowOutcome(attributes) == "failure" && source.Status().Code == codes.Error {
		status.Code = codes.Error
	}

	return &minimalReadOnlySpan{
		ReadOnlySpan: source,
		attributes:   attributes,
		resource: resource.NewSchemaless(
			attribute.String("service.name", "awf"),
		),
		scope:  instrumentation.Scope{Name: "awf"},
		status: status,
	}
}

func minimalAttributes(source []attribute.KeyValue) []attribute.KeyValue {
	attributes := make([]attribute.KeyValue, 0, len(source))
	for _, attr := range source {
		if minimalAttributeAllowed(attr) {
			attributes = append(attributes, attr)
		}
	}
	return attributes
}

func minimalAttributeAllowed(attr attribute.KeyValue) bool {
	switch attr.Value.Type() {
	case attribute.STRING:
		_, allowed := minimalStringAttributes[attr.Key]
		return allowed && strings.TrimSpace(attr.Value.AsString()) != ""
	case attribute.INT64:
		_, allowed := minimalIntAttributes[attr.Key]
		return allowed
	case attribute.BOOL:
		_, allowed := minimalBoolAttributes[attr.Key]
		return allowed
	default:
		return false
	}
}

func minimalWorkflowOutcome(attributes []attribute.KeyValue) string {
	for _, attr := range attributes {
		if attr.Key == "workflow.outcome" {
			return attr.Value.AsString()
		}
	}
	return ""
}

func (s *minimalReadOnlySpan) Attributes() []attribute.KeyValue {
	return append([]attribute.KeyValue(nil), s.attributes...)
}

func (*minimalReadOnlySpan) Links() []sdktrace.Link {
	return nil
}

func (*minimalReadOnlySpan) Events() []sdktrace.Event {
	return nil
}

func (s *minimalReadOnlySpan) Status() sdktrace.Status {
	return s.status
}

func (s *minimalReadOnlySpan) InstrumentationScope() instrumentation.Scope {
	return s.scope
}

func (s *minimalReadOnlySpan) InstrumentationLibrary() instrumentation.Scope {
	return s.scope
}

func (s *minimalReadOnlySpan) Resource() *resource.Resource {
	return s.resource
}

func (*minimalReadOnlySpan) DroppedAttributes() int {
	return 0
}

func (*minimalReadOnlySpan) DroppedLinks() int {
	return 0
}

func (*minimalReadOnlySpan) DroppedEvents() int {
	return 0
}
