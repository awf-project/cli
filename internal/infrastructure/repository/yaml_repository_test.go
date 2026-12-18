package repository

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	domerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/domain/workflow"
)

const fixturesPath = "../../../tests/fixtures/workflows"

type malformedSchemaReferenceCase struct {
	name        string
	schemaYAML  string
	wantPaths   []string
	wantCodes   []schema.DiagnosticCode
	wantReasons []string
}

func TestYAMLRepositoryReportsMalformedSchemaReference(t *testing.T) {
	tests := []malformedSchemaReferenceCase{
		{
			name:        "present empty",
			schemaYAML:  "schema: {}\n",
			wantPaths:   []string{"schema.id", "schema.version"},
			wantCodes:   []schema.DiagnosticCode{"schema_reference_empty", "schema_reference_empty"},
			wantReasons: []string{"schema ID is empty", "schema version is empty"},
		},
		{
			name:        "empty ID",
			schemaYAML:  "schema:\n  id: ''\n  version: 1.2.3\n",
			wantPaths:   []string{"schema.id"},
			wantCodes:   []schema.DiagnosticCode{"schema_reference_empty"},
			wantReasons: []string{"schema ID is empty"},
		},
		{
			name:        "empty version",
			schemaYAML:  "schema:\n  id: awf.workflow\n  version: ''\n",
			wantPaths:   []string{"schema.version"},
			wantCodes:   []schema.DiagnosticCode{"schema_reference_empty"},
			wantReasons: []string{"schema version is empty"},
		},
		{
			name:        "malformed version",
			schemaYAML:  "schema:\n  id: awf.workflow\n  version: not-semver-canary\n",
			wantPaths:   []string{"schema.version"},
			wantCodes:   []schema.DiagnosticCode{"schema_reference_malformed"},
			wantReasons: []string{"schema version is not valid semantic version syntax"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertMalformedSchemaReference(t, tt)
		})
	}

	t.Run("valid schema keeps existing parse errors", func(t *testing.T) {
		dir := t.TempDir()
		source := []byte(`name: existing-parse-error
schema:
  id: awf.workflow
  version: 1.2.3
states:
  initial: broken
  broken:
    type: impossible
`)
		path := filepath.Join(dir, "existing-parse-error.yaml")
		if err := os.WriteFile(path, source, 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		_, err := NewYAMLRepository(dir).Load(context.Background(), "existing-parse-error")
		if err == nil {
			t.Fatal("Load() error = nil, want existing step parse error")
		}
		if !strings.Contains(err.Error(), "unknown step type: impossible") {
			t.Errorf("Load() error = %q, want existing unknown-step diagnostic", err.Error())
		}
	})
}

func assertMalformedSchemaReference(t *testing.T, tt malformedSchemaReferenceCase) {
	t.Helper()

	dir := t.TempDir()
	source := []byte(`name: schema-diagnostic
description: private-description-canary
version: private-workflow-version-canary
plugins:
  private-alias-canary: private-plugin-canary
inputs:
  - name: private-input-canary
    type: string
    default: private-default-canary
env: [PRIVATE_ENV_CANARY]
` + tt.schemaYAML + `states:
  initial: done
  done:
    type: terminal
`)
	path := filepath.Join(dir, "schema-diagnostic.yaml")
	if err := os.WriteFile(path, source, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	repository := NewYAMLRepository(dir)
	rawFromBoundary, boundaryErr := repository.OpenRawWorkflow(context.Background(), "schema-diagnostic")
	if boundaryErr == nil {
		t.Fatal("OpenRawWorkflow() error = nil, want malformed schema reference error")
	}
	if !bytes.Equal(rawFromBoundary.Bytes, source) {
		t.Errorf("OpenRawWorkflow().Bytes differ from source\ngot:  %q\nwant: %q", rawFromBoundary.Bytes, source)
	}
	if rawFromBoundary.Revision != schema.NewRevision(source) {
		t.Errorf("OpenRawWorkflow().Revision = %q, want %q", rawFromBoundary.Revision, schema.NewRevision(source))
	}

	wf, err := repository.Load(context.Background(), "schema-diagnostic")
	if err == nil {
		t.Fatal("Load() error = nil, want malformed schema reference error")
	}
	if wf != nil {
		t.Errorf("Load() workflow = %v, want nil", wf)
	}
	if boundaryErr.Error() != err.Error() {
		t.Errorf("OpenRawWorkflow() error = %q, want Load() diagnostic %q", boundaryErr, err)
	}
	var boundaryInvalid *schema.InvalidReferenceError
	if !errors.As(boundaryErr, &boundaryInvalid) {
		t.Fatalf("OpenRawWorkflow() error chain = %T (%v), want *schema.InvalidReferenceError", boundaryErr, boundaryErr)
	}
	assertSchemaReferenceErrorIsRedacted(t, boundaryErr)

	referenceErrors := collectSchemaReferenceMappingErrors(err)
	if len(referenceErrors) != len(tt.wantPaths) {
		t.Fatalf("Load() schema errors = %d, want %d: %v", len(referenceErrors), len(tt.wantPaths), err)
	}
	for i, referenceErr := range referenceErrors {
		wantMessage := "invalid schema reference at " + tt.wantPaths[i] + ": " + tt.wantReasons[i]
		if referenceErr.Error() != wantMessage {
			t.Errorf("Load() schema error %d = %q, want %q", i, referenceErr.Error(), wantMessage)
		}
		diagnostic, ok := schema.DiagnosticForError(referenceErr)
		if !ok {
			t.Fatalf("DiagnosticForError() did not recognize schema error %d", i)
		}
		if diagnostic.Path != tt.wantPaths[i] || diagnostic.Code != tt.wantCodes[i] {
			t.Errorf("diagnostic %d = (%q, %q), want (%q, %q)", i, diagnostic.Path, diagnostic.Code, tt.wantPaths[i], tt.wantCodes[i])
		}
	}
	var invalid *schema.InvalidReferenceError
	if !errors.As(err, &invalid) {
		t.Fatalf("Load() error chain = %T (%v), want *schema.InvalidReferenceError", err, err)
	}

	var rawCarrier interface{ RawWorkflow() schema.RawWorkflow }
	if !errors.As(err, &rawCarrier) {
		t.Fatalf("Load() error chain = %T (%v), want raw workflow snapshot", err, err)
	}
	raw := rawCarrier.RawWorkflow()
	if !bytes.Equal(raw.Bytes, source) {
		t.Errorf("RawWorkflow().Bytes differ from source\ngot:  %q\nwant: %q", raw.Bytes, source)
	}
	if raw.Revision != schema.NewRevision(source) {
		t.Errorf("RawWorkflow().Revision = %q, want %q", raw.Revision, schema.NewRevision(source))
	}
	raw.Bytes[0] ^= 0xff
	if bytes.Equal(rawCarrier.RawWorkflow().Bytes, raw.Bytes) {
		t.Error("RawWorkflow() retained caller mutation")
	}

	assertSchemaReferenceErrorIsRedacted(t, err)

	after, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("ReadFile() error = %v", readErr)
	}
	if !bytes.Equal(after, source) {
		t.Errorf("Load() changed source bytes\ngot:  %q\nwant: %q", after, source)
	}
}

func collectSchemaReferenceMappingErrors(err error) []*schemaReferenceMappingError {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var collected []*schemaReferenceMappingError
		for _, child := range joined.Unwrap() {
			collected = append(collected, collectSchemaReferenceMappingErrors(child)...)
		}
		return collected
	}
	if mappingErr, ok := err.(*schemaReferenceMappingError); ok {
		return []*schemaReferenceMappingError{mappingErr}
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return collectSchemaReferenceMappingErrors(wrapped.Unwrap())
	}
	return nil
}

func assertSchemaReferenceErrorIsRedacted(t *testing.T, err error) {
	t.Helper()

	for _, secret := range []string{
		"private-description-canary",
		"private-workflow-version-canary",
		"private-plugin-canary",
		"private-default-canary",
		"PRIVATE_ENV_CANARY",
		"not-semver-canary",
	} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("Load() error exposed private YAML value %q", secret)
		}
	}
}

func TestYAMLRepository_Load_ValidSimple(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	wf, err := repo.Load(context.Background(), "valid-simple")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if wf == nil {
		t.Fatal("Load() returned nil workflow")
	}

	if wf.Name != "simple-workflow" {
		t.Errorf("Name = %q, want %q", wf.Name, "simple-workflow")
	}
	if wf.Version != "1.0.0" {
		t.Errorf("Version = %q, want %q", wf.Version, "1.0.0")
	}
	if wf.Initial != "start" {
		t.Errorf("Initial = %q, want %q", wf.Initial, "start")
	}
	if len(wf.Steps) != 3 {
		t.Errorf("Steps count = %d, want 3", len(wf.Steps))
	}

	// Check inputs (added for interpolation testing)
	if len(wf.Inputs) != 2 {
		t.Errorf("Inputs count = %d, want 2", len(wf.Inputs))
	}

	// Check start step
	start, ok := wf.GetStep("start")
	if !ok {
		t.Fatal("start step not found")
	}
	if start.Type != workflow.StepTypeCommand {
		t.Errorf("start.Type = %v, want %v", start.Type, workflow.StepTypeCommand)
	}
	expectedCmd := `echo "hello world"`
	if start.Command != expectedCmd {
		t.Errorf("start.Command = %q, want %q", start.Command, expectedCmd)
	}
	if start.OnSuccess != "done" {
		t.Errorf("start.OnSuccess = %q, want %q", start.OnSuccess, "done")
	}
}

func TestYAMLRepository_Load_ValidFull(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	wf, err := repo.Load(context.Background(), "valid-full")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if wf == nil {
		t.Fatal("Load() returned nil workflow")
	}

	// Check metadata
	if wf.Name != "full-workflow" {
		t.Errorf("Name = %q, want %q", wf.Name, "full-workflow")
	}
	if len(wf.Tags) != 2 {
		t.Errorf("Tags count = %d, want 2", len(wf.Tags))
	}

	// Check inputs
	if len(wf.Inputs) != 2 {
		t.Errorf("Inputs count = %d, want 2", len(wf.Inputs))
	}
	if wf.Inputs[0].Name != "file_path" {
		t.Errorf("Inputs[0].Name = %q, want %q", wf.Inputs[0].Name, "file_path")
	}
	if wf.Inputs[0].Validation == nil {
		t.Error("Inputs[0].Validation is nil")
	} else if !wf.Inputs[0].Validation.FileExists {
		t.Error("Inputs[0].Validation.FileExists = false, want true")
	}

	// Check env
	if len(wf.Env) != 2 {
		t.Errorf("Env count = %d, want 2", len(wf.Env))
	}

	// Check workflow hooks
	if len(wf.Hooks.WorkflowStart) != 1 {
		t.Errorf("Hooks.WorkflowStart count = %d, want 1", len(wf.Hooks.WorkflowStart))
	}

	// Check extract step with retry and capture
	extract, ok := wf.GetStep("extract")
	if !ok {
		t.Fatal("extract step not found")
	}
	if extract.Capture == nil {
		t.Error("extract.Capture is nil")
	} else if extract.Capture.Stdout != "file_content" {
		t.Errorf("extract.Capture.Stdout = %q, want %q", extract.Capture.Stdout, "file_content")
	}
	if extract.Retry == nil {
		t.Error("extract.Retry is nil")
	} else {
		if extract.Retry.MaxAttempts != 3 {
			t.Errorf("extract.Retry.MaxAttempts = %d, want 3", extract.Retry.MaxAttempts)
		}
		if extract.Retry.Backoff != "exponential" {
			t.Errorf("extract.Retry.Backoff = %q, want %q", extract.Retry.Backoff, "exponential")
		}
	}

	// Check validate step with hooks
	validate, ok := wf.GetStep("validate")
	if !ok {
		t.Fatal("validate step not found")
	}
	if len(validate.Hooks.Pre) != 1 {
		t.Errorf("validate.Hooks.Pre count = %d, want 1", len(validate.Hooks.Pre))
	}

	// Check parallel step
	process, ok := wf.GetStep("process")
	if !ok {
		t.Fatal("process step not found")
	}
	if process.Type != workflow.StepTypeParallel {
		t.Errorf("process.Type = %v, want %v", process.Type, workflow.StepTypeParallel)
	}
	if len(process.Branches) != 2 {
		t.Errorf("process.Branches count = %d, want 2", len(process.Branches))
	}
	if process.Strategy != "all_succeed" {
		t.Errorf("process.Strategy = %q, want %q", process.Strategy, "all_succeed")
	}
}

func TestYAMLRepository_Load_NonExistent(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	wf, err := repo.Load(context.Background(), "nonexistent")
	if err == nil {
		t.Fatal("Load() error = nil, want error for non-existent file")
	}

	// Check it's a StructuredError with USER.INPUT.MISSING_FILE code
	structErr, ok := err.(*domerrors.StructuredError)
	if !ok {
		t.Fatalf("error type = %T, want *domerrors.StructuredError", err)
	}
	if structErr.Code != domerrors.ErrorCodeUserInputMissingFile {
		t.Errorf("error code = %v, want %v", structErr.Code, domerrors.ErrorCodeUserInputMissingFile)
	}

	if wf != nil {
		t.Errorf("Load() = %v, want nil", wf)
	}
}

func TestYAMLRepository_Load_InvalidSyntax(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	_, err := repo.Load(context.Background(), "invalid-syntax")
	if err == nil {
		t.Fatal("Load() error = nil, want error")
	}

	// Check it's a StructuredError with WORKFLOW.PARSE.YAML_SYNTAX code
	structErr, ok := err.(*domerrors.StructuredError)
	if !ok {
		t.Fatalf("error type = %T, want *domerrors.StructuredError", err)
	}
	if structErr.Code != domerrors.ErrorCodeWorkflowParseYAMLSyntax {
		t.Errorf("error code = %v, want %v", structErr.Code, domerrors.ErrorCodeWorkflowParseYAMLSyntax)
	}

	// Check that file detail is present
	if structErr.Details == nil {
		t.Fatal("StructuredError.Details is nil")
	}
	if _, ok := structErr.Details["file"]; !ok {
		t.Error("StructuredError.Details[\"file\"] not present")
	}
}

func TestYAMLRepository_Load_MissingName(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	_, err := repo.Load(context.Background(), "invalid-missing-name")
	if err == nil {
		t.Fatal("Load() error = nil, want error")
	}

	// Check it's a StructuredError with WORKFLOW.PARSE.YAML_SYNTAX code
	structErr, ok := err.(*domerrors.StructuredError)
	if !ok {
		t.Fatalf("error type = %T, want *domerrors.StructuredError", err)
	}
	if structErr.Code != domerrors.ErrorCodeWorkflowParseYAMLSyntax {
		t.Errorf("error code = %v, want %v", structErr.Code, domerrors.ErrorCodeWorkflowParseYAMLSyntax)
	}

	// Check that field detail is present
	if structErr.Details == nil {
		t.Fatal("StructuredError.Details is nil")
	}
	if field, ok := structErr.Details["field"]; !ok {
		t.Error("StructuredError.Details[\"field\"] not present")
	} else if field != "name" {
		t.Errorf("StructuredError.Details[\"field\"] = %q, want %q", field, "name")
	}
}

func TestYAMLRepository_Load_BadStateRef(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	_, err := repo.Load(context.Background(), "invalid-bad-state-ref")
	if err == nil {
		t.Fatal("Load() error = nil, want error for bad state reference")
	}
	// This should fail domain validation for unreachable terminal
}

func TestYAMLRepository_List(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	names, err := repo.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}

	// Should find at least the valid workflows
	if len(names) < 2 {
		t.Errorf("List() returned %d names, want at least 2", len(names))
	}

	// Check valid-simple is in the list
	found := false
	for _, name := range names {
		if name == "valid-simple" {
			found = true
			break
		}
	}
	if !found {
		t.Error("List() did not include valid-simple")
	}
}

func TestYAMLRepository_Exists(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	tests := []struct {
		name   string
		exists bool
	}{
		{"valid-simple", true},
		{"valid-full", true},
		{"nonexistent", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exists, err := repo.Exists(context.Background(), tt.name)
			if err != nil {
				t.Fatalf("Exists() error = %v", err)
			}
			if exists != tt.exists {
				t.Errorf("Exists() = %v, want %v", exists, tt.exists)
			}
		})
	}
}

func TestYAMLRepository_Load_WithYamlExtension(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	// Should work with .yaml extension
	wf, err := repo.Load(context.Background(), "valid-simple.yaml")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if wf == nil {
		t.Fatal("Load() returned nil workflow")
	}
	if wf.Name != "simple-workflow" {
		t.Errorf("Name = %q, want %q", wf.Name, "simple-workflow")
	}
}

func TestYAMLRepository_Load_WithDir(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	wf, err := repo.Load(context.Background(), "valid-with-dir")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if wf == nil {
		t.Fatal("Load() returned nil workflow")
	}

	// Check build step has absolute dir
	build, ok := wf.GetStep("build")
	if !ok {
		t.Fatal("build step not found")
	}
	if build.Dir != "/tmp/project" {
		t.Errorf("build.Dir = %q, want %q", build.Dir, "/tmp/project")
	}

	// Check test step has interpolated dir
	test, ok := wf.GetStep("test")
	if !ok {
		t.Fatal("test step not found")
	}
	if test.Dir != "{{inputs.project_path}}" {
		t.Errorf("test.Dir = %q, want %q", test.Dir, "{{inputs.project_path}}")
	}

	// Check done step has no dir (terminal)
	done, ok := wf.GetStep("done")
	if !ok {
		t.Fatal("done step not found")
	}
	if done.Dir != "" {
		t.Errorf("done.Dir = %q, want empty", done.Dir)
	}
}

func loadTimeoutPresenceWorkflow(t *testing.T) (*workflow.Workflow, string, []byte) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "timeout-presence.yaml")
	source := []byte(`name: timeout-presence
states:
  initial: omitted
  omitted:
    type: step
    command: "true"
    on_success: done
  explicit_zero:
    type: step
    command: "true"
    timeout: 0
    on_success: done
  integer_seconds:
    type: step
    command: "true"
    timeout: 15
    on_success: done
  go_duration:
    type: step
    command: "true"
    timeout: 2m30s
    on_success: done
  done:
    type: terminal
`)
	if err := os.WriteFile(path, source, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	wf, err := NewYAMLRepository(dir).Load(context.Background(), "timeout-presence")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	return wf, path, source
}

func TestYAMLRepository_Timeout(t *testing.T) {
	wf, _, _ := loadTimeoutPresenceWorkflow(t)
	tests := []struct {
		name    string
		want    int
		wantSet bool
	}{
		{name: "omitted", want: 0, wantSet: false},
		{name: "explicit_zero", want: 0, wantSet: true},
		{name: "integer_seconds", want: 15, wantSet: true},
		{name: "go_duration", want: 150, wantSet: true},
	}
	for _, tt := range tests {
		step, ok := wf.GetStep(tt.name)
		if !ok {
			t.Fatalf("step %q not found", tt.name)
		}
		if step.Timeout != tt.want || step.TimeoutSet != tt.wantSet {
			t.Errorf("step %q timeout = (%d, %t), want (%d, %t)", tt.name, step.Timeout, step.TimeoutSet, tt.want, tt.wantSet)
		}
	}
}

func TestYAMLRepository_LoadDoesNotRewriteWorkflow(t *testing.T) {
	_, path, source := loadTimeoutPresenceWorkflow(t)
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !bytes.Equal(after, source) {
		t.Errorf("Load() changed source bytes\ngot:  %q\nwant: %q", after, source)
	}
}

func TestYAMLRepository_ImplementsInterface(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	// This compilation check ensures YAMLRepository implements WorkflowRepository
	var _ interface {
		Load(context.Context, string) (*workflow.Workflow, error)
		List(context.Context) ([]string, error)
		Exists(context.Context, string) (bool, error)
	} = repo
}

func TestParseDuration(t *testing.T) {
	tests := []struct {
		input   string
		wantSec int
		wantErr bool
	}{
		{"5s", 5, false},
		{"30s", 30, false},
		{"2m", 120, false},
		{"1h", 3600, false},
		{"1m30s", 90, false},
		{"60", 60, false}, // plain integer as seconds
		{"invalid", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			d, err := parseDuration(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseDuration(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
				return
			}
			if !tt.wantErr && int(d.Seconds()) != tt.wantSec {
				t.Errorf("parseDuration(%q) = %v, want %d seconds", tt.input, d, tt.wantSec)
			}
		})
	}
}

func TestYAMLRepository_Load_LoopWithIntegerMaxIterations(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	wf, err := repo.Load(context.Background(), "loop-foreach")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if wf == nil {
		t.Fatal("Load() returned nil workflow")
	}

	// Get the for_each step
	processFiles, ok := wf.GetStep("process_files")
	if !ok {
		t.Fatal("process_files step not found")
	}

	if processFiles.Type != workflow.StepTypeForEach {
		t.Errorf("process_files.Type = %v, want %v", processFiles.Type, workflow.StepTypeForEach)
	}
	if processFiles.Loop == nil {
		t.Fatal("process_files.Loop is nil")
	}

	// Verify integer max_iterations parsing
	if processFiles.Loop.MaxIterations != 10 {
		t.Errorf("Loop.MaxIterations = %d, want 10", processFiles.Loop.MaxIterations)
	}
	if processFiles.Loop.MaxIterationsExpr != "" {
		t.Errorf("Loop.MaxIterationsExpr = %q, want empty", processFiles.Loop.MaxIterationsExpr)
	}
	if processFiles.Loop.IsMaxIterationsDynamic() {
		t.Error("Loop.IsMaxIterationsDynamic() = true, want false")
	}
}

func TestYAMLRepository_Load_LoopWithDynamicMaxIterations(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	wf, err := repo.Load(context.Background(), "loop-dynamic")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if wf == nil {
		t.Fatal("Load() returned nil workflow")
	}

	// Get the for_each step with dynamic max_iterations
	countLoop, ok := wf.GetStep("count_loop")
	if !ok {
		t.Fatal("count_loop step not found")
	}

	if countLoop.Type != workflow.StepTypeForEach {
		t.Errorf("count_loop.Type = %v, want %v", countLoop.Type, workflow.StepTypeForEach)
	}
	if countLoop.Loop == nil {
		t.Fatal("count_loop.Loop is nil")
	}

	// Verify dynamic max_iterations parsing
	if countLoop.Loop.MaxIterations != 0 {
		t.Errorf("Loop.MaxIterations = %d, want 0 (expression mode)", countLoop.Loop.MaxIterations)
	}
	// Go template syntax requires dot prefix for accessing map values
	expectedExpr := "{{.inputs.limit}}"
	if countLoop.Loop.MaxIterationsExpr != expectedExpr {
		t.Errorf("Loop.MaxIterationsExpr = %q, want %q", countLoop.Loop.MaxIterationsExpr, expectedExpr)
	}
	if !countLoop.Loop.IsMaxIterationsDynamic() {
		t.Error("Loop.IsMaxIterationsDynamic() = false, want true")
	}
}

func TestYAMLRepository_Load_LoopWithDynamicMaxIterationsFromEnv(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	wf, err := repo.Load(context.Background(), "loop-dynamic-env")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if wf == nil {
		t.Fatal("Load() returned nil workflow")
	}

	// Get the for_each step with env-based max_iterations
	processLoop, ok := wf.GetStep("process_loop")
	if !ok {
		t.Fatal("process_loop step not found")
	}

	if processLoop.Loop == nil {
		t.Fatal("process_loop.Loop is nil")
	}

	// Verify env-based expression parsing
	// Go template syntax requires dot prefix for accessing map values
	expectedExpr := "{{.env.LOOP_LIMIT}}"
	if processLoop.Loop.MaxIterationsExpr != expectedExpr {
		t.Errorf("Loop.MaxIterationsExpr = %q, want %q", processLoop.Loop.MaxIterationsExpr, expectedExpr)
	}
	if !processLoop.Loop.IsMaxIterationsDynamic() {
		t.Error("Loop.IsMaxIterationsDynamic() = false, want true")
	}
}

func TestYAMLRepository_Load_LoopWithArithmeticMaxIterations(t *testing.T) {
	repo := NewYAMLRepository(fixturesPath)

	wf, err := repo.Load(context.Background(), "loop-dynamic-arithmetic")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if wf == nil {
		t.Fatal("Load() returned nil workflow")
	}

	// Get the for_each step with arithmetic expression
	retryLoop, ok := wf.GetStep("retry_loop")
	if !ok {
		t.Fatal("retry_loop step not found")
	}

	if retryLoop.Loop == nil {
		t.Fatal("retry_loop.Loop is nil")
	}

	// Verify arithmetic expression parsing
	// Arithmetic uses separate templates: {{.inputs.pages}} * {{.inputs.retries_per_page}}
	expectedExpr := "{{.inputs.pages}} * {{.inputs.retries_per_page}}"
	if retryLoop.Loop.MaxIterationsExpr != expectedExpr {
		t.Errorf("Loop.MaxIterationsExpr = %q, want %q", retryLoop.Loop.MaxIterationsExpr, expectedExpr)
	}
	if !retryLoop.Loop.IsMaxIterationsDynamic() {
		t.Error("Loop.IsMaxIterationsDynamic() = false, want true")
	}
	if retryLoop.Loop.MaxIterations != 0 {
		t.Errorf("Loop.MaxIterations = %d, want 0 (expression mode)", retryLoop.Loop.MaxIterations)
	}
}

// TestYAMLRepository_Load_MCPProxyEmptyProxy_PreservesDomainCode is a regression
// test for bug #2/#3: when MCPProxyConfig.Validate returns a USER.MCP_PROXY.*
// error, the load pipeline must propagate it as-is instead of wrapping it inside
// a WORKFLOW.PARSE.YAML_SYNTAX StructuredError.
func TestYAMLRepository_Load_MCPProxyEmptyProxy_PreservesDomainCode(t *testing.T) {
	const mcpFixturesPath = "../../../tests/fixtures/mcp_proxy"
	repo := NewYAMLRepository(mcpFixturesPath)

	// Use a fixture with enable:true and intercept_builtins:false and no plugin_tools
	// so the EMPTY_PROXY validation fires.
	_, err := repo.Load(context.Background(), "mcp-proxy-empty-proxy-enabled-test")
	if err == nil {
		t.Fatal("Load() error = nil, want USER.MCP_PROXY.EMPTY_PROXY error")
	}

	// The error must be (or wrap) a StructuredError with the USER.MCP_PROXY.EMPTY_PROXY
	// code — NOT WORKFLOW.PARSE.YAML_SYNTAX.
	var structErr *domerrors.StructuredError
	if !errors.As(err, &structErr) {
		t.Fatalf("error type = %T (%v), want *domerrors.StructuredError", err, err)
	}
	if structErr.Code == domerrors.ErrorCodeWorkflowParseYAMLSyntax {
		t.Errorf("error code = %v, must NOT be WORKFLOW.PARSE.YAML_SYNTAX; YAML syntax hints would fire spuriously", structErr.Code)
	}
	if structErr.Code != domerrors.ErrorCodeUserMCPProxyEmptyProxy {
		t.Errorf("error code = %v, want %v", structErr.Code, domerrors.ErrorCodeUserMCPProxyEmptyProxy)
	}
}

// TestYAMLRepository_Load_MCPProxyMultiError_ReturnsAllErrors is a regression
// test for bug #4: when multiple steps fail MCP proxy validation, all errors
// must be reachable in the returned error (via errors.As on a joined chain),
// not just the first one.
func TestYAMLRepository_Load_MCPProxyMultiError_ReturnsAllErrors(t *testing.T) {
	const mcpFixturesPath = "../../../tests/fixtures/mcp_proxy"
	repo := NewYAMLRepository(mcpFixturesPath)

	_, err := repo.Load(context.Background(), "mcp-proxy-multi-error-test")
	if err == nil {
		t.Fatal("Load() error = nil, want USER.MCP_PROXY.* errors")
	}

	// Walk the full error tree to collect all StructuredErrors.
	collected := collectAllStructuredErrors(err)
	if len(collected) < 2 {
		t.Errorf("expected at least 2 StructuredErrors (EMPTY_PROXY + NAME_COLLISION), got %d: %v", len(collected), err)
	}

	codes := make(map[domerrors.ErrorCode]bool, len(collected))
	for _, se := range collected {
		codes[se.Code] = true
	}
	if !codes[domerrors.ErrorCodeUserMCPProxyEmptyProxy] {
		t.Errorf("USER.MCP_PROXY.EMPTY_PROXY not found in errors; codes seen: %v", codes)
	}
	if !codes[domerrors.ErrorCodeUserMCPProxyNameCollision] {
		t.Errorf("USER.MCP_PROXY.NAME_COLLISION not found in errors; codes seen: %v", codes)
	}
}

// collectAllStructuredErrors walks err (including errors.Join multi-errors) and
// returns every *domerrors.StructuredError found anywhere in the tree.
func collectAllStructuredErrors(err error) []*domerrors.StructuredError {
	if err == nil {
		return nil
	}
	switch v := err.(type) {
	case *domerrors.StructuredError:
		return []*domerrors.StructuredError{v}
	case interface{ Unwrap() []error }:
		var result []*domerrors.StructuredError
		for _, sub := range v.Unwrap() {
			result = append(result, collectAllStructuredErrors(sub)...)
		}
		return result
	case interface{ Unwrap() error }:
		return collectAllStructuredErrors(v.Unwrap())
	}
	return nil
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
