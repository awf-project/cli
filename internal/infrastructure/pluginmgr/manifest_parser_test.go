package pluginmgr

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/pkg/plugin/sdk"
)

const fixturesPath = "../../../tests/fixtures/plugins"

func TestNewManifestParser(t *testing.T) {
	parser := NewManifestParser()
	if parser == nil {
		t.Fatal("NewManifestParser() returned nil")
	}
}

func TestManifestParser_ParseFile_ValidSimple(t *testing.T) {
	parser := NewManifestParser()
	path := filepath.Join(fixturesPath, "valid-simple", "plugin.yaml")

	manifest, err := parser.ParseFile(path)
	if err != nil {
		t.Fatalf("ParseFile() error = %v", err)
	}
	if manifest == nil {
		t.Fatal("ParseFile() returned nil manifest")
	}

	// Check required fields
	if manifest.Name != "awf-plugin-simple" {
		t.Errorf("Name = %q, want %q", manifest.Name, "awf-plugin-simple")
	}
	if manifest.Version != "1.0.0" {
		t.Errorf("Version = %q, want %q", manifest.Version, "1.0.0")
	}
	if manifest.AWFVersion != ">=0.4.0" {
		t.Errorf("AWFVersion = %q, want %q", manifest.AWFVersion, ">=0.4.0")
	}

	// Check capabilities
	if len(manifest.Capabilities) != 1 {
		t.Errorf("Capabilities count = %d, want 1", len(manifest.Capabilities))
	}
	if !manifest.HasCapability(pluginmodel.CapabilityOperations) {
		t.Error("expected operations capability")
	}

	// Check optional fields are empty/nil
	if manifest.Description != "" {
		t.Errorf("Description = %q, want empty", manifest.Description)
	}
	if manifest.Author != "" {
		t.Errorf("Author = %q, want empty", manifest.Author)
	}
	if manifest.License != "" {
		t.Errorf("License = %q, want empty", manifest.License)
	}
	if manifest.Homepage != "" {
		t.Errorf("Homepage = %q, want empty", manifest.Homepage)
	}
	if len(manifest.Config) > 0 {
		t.Errorf("Config should be empty, got %d fields", len(manifest.Config))
	}
}

//nolint:gocognit // Comprehensive manifest validation test covers all fields.
func TestManifestParser_ParseFile_ValidFull(t *testing.T) {
	parser := NewManifestParser()
	path := filepath.Join(fixturesPath, "valid-full", "plugin.yaml")

	manifest, err := parser.ParseFile(path)
	if err != nil {
		t.Fatalf("ParseFile() error = %v", err)
	}
	if manifest == nil {
		t.Fatal("ParseFile() returned nil manifest")
	}

	// Check required fields
	if manifest.Name != "awf-plugin-slack" {
		t.Errorf("Name = %q, want %q", manifest.Name, "awf-plugin-slack")
	}
	if manifest.Version != "1.2.3" {
		t.Errorf("Version = %q, want %q", manifest.Version, "1.2.3")
	}
	if manifest.AWFVersion != ">=0.4.0" {
		t.Errorf("AWFVersion = %q, want %q", manifest.AWFVersion, ">=0.4.0")
	}

	// Check optional metadata fields
	if manifest.Description != "Slack notifications for AWF workflows" {
		t.Errorf("Description = %q, want %q", manifest.Description, "Slack notifications for AWF workflows")
	}
	if manifest.Author != "Jane Developer <jane@example.com>" {
		t.Errorf("Author = %q, want %q", manifest.Author, "Jane Developer <jane@example.com>")
	}
	if manifest.License != "MIT" {
		t.Errorf("License = %q, want %q", manifest.License, "MIT")
	}
	if manifest.Homepage != "https://github.com/example/awf-plugin-slack" {
		t.Errorf("Homepage = %q, want %q", manifest.Homepage, "https://github.com/example/awf-plugin-slack")
	}

	// Check capabilities
	if len(manifest.Capabilities) != 3 {
		t.Errorf("Capabilities count = %d, want 3", len(manifest.Capabilities))
	}
	if !manifest.HasCapability(pluginmodel.CapabilityOperations) {
		t.Error("expected operations capability")
	}
	if !manifest.HasCapability(pluginmodel.CapabilityStepTypes) {
		t.Error("expected step_types capability")
	}
	if !manifest.HasCapability(pluginmodel.CapabilityEvents) {
		t.Error("expected events capability")
	}

	// Check config fields
	if manifest.Config == nil {
		t.Fatal("Config is nil")
	}
	if len(manifest.Config) != 5 {
		t.Errorf("Config count = %d, want 5", len(manifest.Config))
	}

	// Check webhook_url config
	webhookURL, ok := manifest.Config["webhook_url"]
	if !ok {
		t.Fatal("webhook_url config field not found")
	}
	if webhookURL.Type != pluginmodel.ConfigTypeString {
		t.Errorf("webhook_url.Type = %q, want %q", webhookURL.Type, pluginmodel.ConfigTypeString)
	}
	if !webhookURL.Required {
		t.Error("webhook_url.Required = false, want true")
	}
	if webhookURL.Description != "Slack webhook URL for sending notifications" {
		t.Errorf("webhook_url.Description = %q", webhookURL.Description)
	}

	// Check channel config with default
	channel, ok := manifest.Config["channel"]
	if !ok {
		t.Fatal("channel config field not found")
	}
	if channel.Type != pluginmodel.ConfigTypeString {
		t.Errorf("channel.Type = %q, want %q", channel.Type, pluginmodel.ConfigTypeString)
	}
	if channel.Required {
		t.Error("channel.Required = true, want false")
	}
	if channel.Default != "#general" {
		t.Errorf("channel.Default = %v, want %q", channel.Default, "#general")
	}

	// Check boolean config
	notifyOnFailure, ok := manifest.Config["notify_on_failure"]
	if !ok {
		t.Fatal("notify_on_failure config field not found")
	}
	if notifyOnFailure.Type != pluginmodel.ConfigTypeBoolean {
		t.Errorf("notify_on_failure.Type = %q, want %q", notifyOnFailure.Type, pluginmodel.ConfigTypeBoolean)
	}
	if notifyOnFailure.Default != true {
		t.Errorf("notify_on_failure.Default = %v, want true", notifyOnFailure.Default)
	}

	// Check integer config
	retryCount, ok := manifest.Config["retry_count"]
	if !ok {
		t.Fatal("retry_count config field not found")
	}
	if retryCount.Type != pluginmodel.ConfigTypeInteger {
		t.Errorf("retry_count.Type = %q, want %q", retryCount.Type, pluginmodel.ConfigTypeInteger)
	}
	// YAML parses integers as int, but Default is any
	switch v := retryCount.Default.(type) {
	case int:
		if v != 3 {
			t.Errorf("retry_count.Default = %d, want 3", v)
		}
	case float64:
		if int(v) != 3 {
			t.Errorf("retry_count.Default = %v, want 3", v)
		}
	default:
		t.Errorf("retry_count.Default type = %T, want int or float64", retryCount.Default)
	}

	// Check enum config
	logLevel, ok := manifest.Config["log_level"]
	if !ok {
		t.Fatal("log_level config field not found")
	}
	if len(logLevel.Enum) != 4 {
		t.Errorf("log_level.Enum count = %d, want 4", len(logLevel.Enum))
	}
	expectedEnum := []string{"debug", "info", "warn", "error"}
	for i, v := range expectedEnum {
		if i < len(logLevel.Enum) && logLevel.Enum[i] != v {
			t.Errorf("log_level.Enum[%d] = %q, want %q", i, logLevel.Enum[i], v)
		}
	}

	// Check events section
	if len(manifest.Events.Subscribe) != 2 {
		t.Errorf("Events.Subscribe count = %d, want 2", len(manifest.Events.Subscribe))
	}
	expectedSubscribe := []string{"workflow.*", "step.*"}
	for i, v := range expectedSubscribe {
		if i < len(manifest.Events.Subscribe) && manifest.Events.Subscribe[i] != v {
			t.Errorf("Events.Subscribe[%d] = %q, want %q", i, manifest.Events.Subscribe[i], v)
		}
	}

	if len(manifest.Events.Emit) != 1 {
		t.Errorf("Events.Emit count = %d, want 1", len(manifest.Events.Emit))
	}
	if len(manifest.Events.Emit) > 0 && manifest.Events.Emit[0] != "custom.notification" {
		t.Errorf("Events.Emit[0] = %q, want %q", manifest.Events.Emit[0], "custom.notification")
	}
}

func TestManifestParser_ParseFile_NonExistent(t *testing.T) {
	parser := NewManifestParser()
	path := filepath.Join(fixturesPath, "nonexistent", "plugin.yaml")

	manifest, err := parser.ParseFile(path)
	if err == nil {
		t.Fatal("ParseFile() error = nil, want error for non-existent file")
	}
	if manifest != nil {
		t.Errorf("ParseFile() manifest = %v, want nil", manifest)
	}

	// Check error is related to file not found
	if !os.IsNotExist(errors.Unwrap(err)) && !strings.Contains(err.Error(), "no such file") {
		t.Logf("Error type: %T, value: %v", err, err)
		// Accept any error for non-existent file
	}
}

func TestManifestParser_ParseFile_InvalidSyntax(t *testing.T) {
	parser := NewManifestParser()
	path := filepath.Join(fixturesPath, "invalid-syntax", "plugin.yaml")

	manifest, err := parser.ParseFile(path)
	if err == nil {
		t.Fatal("ParseFile() error = nil, want error for invalid YAML syntax")
	}
	if manifest != nil {
		t.Errorf("ParseFile() manifest = %v, want nil", manifest)
	}

	// Check it's a ManifestParseError
	var parseErr *ManifestParseError
	if errors.As(err, &parseErr) {
		if parseErr.File == "" {
			t.Error("ManifestParseError.File is empty")
		}
	}
}

func TestManifestParser_ParseFile_MissingName(t *testing.T) {
	parser := NewManifestParser()
	path := filepath.Join(fixturesPath, "invalid-missing-name", "plugin.yaml")

	manifest, err := parser.ParseFile(path)
	if err == nil {
		t.Fatal("ParseFile() error = nil, want error for missing name")
	}
	if manifest != nil {
		t.Errorf("ParseFile() manifest = %v, want nil", manifest)
	}

	// Check error mentions name field
	var parseErr *ManifestParseError
	if errors.As(err, &parseErr) {
		if parseErr.Field != "name" && !strings.Contains(parseErr.Message, "name") {
			t.Errorf("error should mention 'name' field, got: %v", err)
		}
	}
}

func TestManifestParser_ParseFile_MissingVersion(t *testing.T) {
	parser := NewManifestParser()
	path := filepath.Join(fixturesPath, "invalid-missing-version", "plugin.yaml")

	manifest, err := parser.ParseFile(path)
	if err == nil {
		t.Fatal("ParseFile() error = nil, want error for missing version")
	}
	if manifest != nil {
		t.Errorf("ParseFile() manifest = %v, want nil", manifest)
	}

	// Check error mentions version field
	var parseErr *ManifestParseError
	if errors.As(err, &parseErr) {
		if parseErr.Field != "version" && !strings.Contains(parseErr.Message, "version") {
			t.Errorf("error should mention 'version' field, got: %v", err)
		}
	}
}

func TestManifestParser_ParseFile_MissingAWFVersion(t *testing.T) {
	parser := NewManifestParser()
	path := filepath.Join(fixturesPath, "invalid-missing-awf-version", "plugin.yaml")

	manifest, err := parser.ParseFile(path)
	if err == nil {
		t.Fatal("ParseFile() error = nil, want error for missing awf_version")
	}
	if manifest != nil {
		t.Errorf("ParseFile() manifest = %v, want nil", manifest)
	}

	// Check error mentions awf_version field
	var parseErr *ManifestParseError
	if errors.As(err, &parseErr) {
		if parseErr.Field != "awf_version" && !strings.Contains(parseErr.Message, "awf_version") {
			t.Errorf("error should mention 'awf_version' field, got: %v", err)
		}
	}
}

func TestManifestParser_Parse_FromReader(t *testing.T) {
	parser := NewManifestParser()
	yamlContent := `
name: test-plugin
version: 2.0.0
awf_version: ">=0.4.0"
capabilities:
  - validators
`
	reader := strings.NewReader(yamlContent)

	manifest, err := parser.Parse(reader)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if manifest == nil {
		t.Fatal("Parse() returned nil manifest")
	}

	if manifest.Name != "test-plugin" {
		t.Errorf("Name = %q, want %q", manifest.Name, "test-plugin")
	}
	if manifest.Version != "2.0.0" {
		t.Errorf("Version = %q, want %q", manifest.Version, "2.0.0")
	}
	if !manifest.HasCapability(pluginmodel.CapabilityValidators) {
		t.Error("expected validators capability")
	}
}

func TestManifestParser_Parse_EmptyReader(t *testing.T) {
	parser := NewManifestParser()
	reader := strings.NewReader("")

	manifest, err := parser.Parse(reader)
	if err == nil {
		t.Fatal("Parse() error = nil, want error for empty content")
	}
	if manifest != nil {
		t.Errorf("Parse() manifest = %v, want nil", manifest)
	}
}

func TestManifestParser_Parse_InvalidYAML(t *testing.T) {
	parser := NewManifestParser()
	yamlContent := `
name: test
  version: 1.0.0
`
	reader := strings.NewReader(yamlContent)

	manifest, err := parser.Parse(reader)
	if err == nil {
		t.Fatal("Parse() error = nil, want error for invalid YAML")
	}
	if manifest != nil {
		t.Errorf("Parse() manifest = %v, want nil", manifest)
	}
}

func TestManifestParser_Parse_AllCapabilities(t *testing.T) {
	parser := NewManifestParser()
	yamlContent := `
name: full-cap-plugin
version: 1.0.0
awf_version: ">=0.4.0"
capabilities:
  - operations
  - step_types
  - validators
`
	reader := strings.NewReader(yamlContent)

	manifest, err := parser.Parse(reader)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if manifest == nil {
		t.Fatal("Parse() returned nil manifest")
	}

	if len(manifest.Capabilities) != 3 {
		t.Errorf("Capabilities count = %d, want 3", len(manifest.Capabilities))
	}
	if !manifest.HasCapability(pluginmodel.CapabilityOperations) {
		t.Error("expected operations capability")
	}
	if !manifest.HasCapability(pluginmodel.CapabilityStepTypes) {
		t.Error("expected step_types capability")
	}
	if !manifest.HasCapability(pluginmodel.CapabilityValidators) {
		t.Error("expected validators capability")
	}
}

func TestManifestParser_Parse_ConfigTypes(t *testing.T) {
	parser := NewManifestParser()
	yamlContent := `
name: config-types-plugin
version: 1.0.0
awf_version: ">=0.4.0"
capabilities:
  - operations
config:
  string_field:
    type: string
    required: true
    description: A string field
  integer_field:
    type: integer
    required: false
    default: 42
  boolean_field:
    type: boolean
    default: false
`
	reader := strings.NewReader(yamlContent)

	manifest, err := parser.Parse(reader)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if manifest == nil {
		t.Fatal("Parse() returned nil manifest")
	}

	if len(manifest.Config) != 3 {
		t.Errorf("Config count = %d, want 3", len(manifest.Config))
	}

	// Check string field
	stringField, ok := manifest.Config["string_field"]
	if !ok {
		t.Fatal("string_field not found")
	}
	if stringField.Type != pluginmodel.ConfigTypeString {
		t.Errorf("string_field.Type = %q, want %q", stringField.Type, pluginmodel.ConfigTypeString)
	}
	if !stringField.Required {
		t.Error("string_field.Required = false, want true")
	}

	// Check integer field
	intField, ok := manifest.Config["integer_field"]
	if !ok {
		t.Fatal("integer_field not found")
	}
	if intField.Type != pluginmodel.ConfigTypeInteger {
		t.Errorf("integer_field.Type = %q, want %q", intField.Type, pluginmodel.ConfigTypeInteger)
	}

	// Check boolean field
	boolField, ok := manifest.Config["boolean_field"]
	if !ok {
		t.Fatal("boolean_field not found")
	}
	if boolField.Type != pluginmodel.ConfigTypeBoolean {
		t.Errorf("boolean_field.Type = %q, want %q", boolField.Type, pluginmodel.ConfigTypeBoolean)
	}
}

func TestManifestParseError_Error(t *testing.T) {
	tests := []struct {
		name     string
		err      *ManifestParseError
		contains []string
	}{
		{
			name: "with file and field",
			err: &ManifestParseError{
				File:    "/path/to/plugin.yaml",
				Field:   "config.webhook_url",
				Message: "required field missing",
			},
			contains: []string{"/path/to/plugin.yaml", "config.webhook_url", "required field missing"},
		},
		{
			name: "with file only",
			err: &ManifestParseError{
				File:    "/path/to/plugin.yaml",
				Message: "invalid YAML syntax",
			},
			contains: []string{"/path/to/plugin.yaml", "invalid YAML syntax"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errStr := tt.err.Error()
			for _, s := range tt.contains {
				if !strings.Contains(errStr, s) {
					t.Errorf("Error() = %q, should contain %q", errStr, s)
				}
			}
		})
	}
}

func TestManifestParseError_Unwrap(t *testing.T) {
	cause := errors.New("underlying error")
	err := &ManifestParseError{
		File:    "plugin.yaml",
		Message: "parse failed",
		Cause:   cause,
	}

	unwrapped := err.Unwrap()
	if unwrapped != cause {
		t.Errorf("Unwrap() = %v, want %v", unwrapped, cause)
	}
}

func TestNewManifestParseError(t *testing.T) {
	err := NewManifestParseError("/path/plugin.yaml", "name", "required")

	if err.File != "/path/plugin.yaml" {
		t.Errorf("File = %q, want %q", err.File, "/path/plugin.yaml")
	}
	if err.Field != "name" {
		t.Errorf("Field = %q, want %q", err.Field, "name")
	}
	if err.Message != "required" {
		t.Errorf("Message = %q, want %q", err.Message, "required")
	}
	if err.Cause != nil {
		t.Errorf("Cause = %v, want nil", err.Cause)
	}
}

func TestWrapManifestParseError(t *testing.T) {
	cause := errors.New("yaml: line 5: did not find expected key")
	err := WrapManifestParseError("/path/plugin.yaml", cause)

	if err.File != "/path/plugin.yaml" {
		t.Errorf("File = %q, want %q", err.File, "/path/plugin.yaml")
	}
	if err.Cause != cause {
		t.Errorf("Cause = %v, want %v", err.Cause, cause)
	}
	if !strings.Contains(err.Message, "yaml") {
		t.Errorf("Message = %q, should contain 'yaml'", err.Message)
	}
}

// Table-driven tests for edge cases
func TestManifestParser_ParseFile_EdgeCases(t *testing.T) {
	parser := NewManifestParser()

	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"valid-simple", filepath.Join(fixturesPath, "valid-simple", "plugin.yaml"), false},
		{"valid-full", filepath.Join(fixturesPath, "valid-full", "plugin.yaml"), false},
		{"invalid-syntax", filepath.Join(fixturesPath, "invalid-syntax", "plugin.yaml"), true},
		{"invalid-missing-name", filepath.Join(fixturesPath, "invalid-missing-name", "plugin.yaml"), true},
		{"invalid-missing-version", filepath.Join(fixturesPath, "invalid-missing-version", "plugin.yaml"), true},
		{"invalid-missing-awf-version", filepath.Join(fixturesPath, "invalid-missing-awf-version", "plugin.yaml"), true},
		{"nonexistent", filepath.Join(fixturesPath, "nonexistent", "plugin.yaml"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manifest, err := parser.ParseFile(tt.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseFile() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && manifest == nil {
				t.Error("ParseFile() returned nil manifest for valid file")
			}
			if tt.wantErr && manifest != nil {
				t.Error("ParseFile() returned non-nil manifest for invalid file")
			}
		})
	}
}

func TestManifestParser_Parse_EventsSection(t *testing.T) {
	parser := NewManifestParser()
	yamlContent := `
name: events-test-plugin
version: 1.0.0
awf_version: ">=0.4.0"
capabilities:
  - operations
  - events
events:
  subscribe:
    - "workflow.*"
    - "step.started"
    - "custom.event"
  emit:
    - "notification.sent"
    - "alert.triggered"
`
	reader := strings.NewReader(yamlContent)

	manifest, err := parser.Parse(reader)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if manifest == nil {
		t.Fatal("Parse() returned nil manifest")
	}

	if !manifest.HasCapability(pluginmodel.CapabilityEvents) {
		t.Error("expected events capability")
	}

	if len(manifest.Events.Subscribe) != 3 {
		t.Errorf("Events.Subscribe count = %d, want 3", len(manifest.Events.Subscribe))
	}
	expectedSubscribe := []string{"workflow.*", "step.started", "custom.event"}
	for i, v := range expectedSubscribe {
		if i < len(manifest.Events.Subscribe) && manifest.Events.Subscribe[i] != v {
			t.Errorf("Events.Subscribe[%d] = %q, want %q", i, manifest.Events.Subscribe[i], v)
		}
	}

	if len(manifest.Events.Emit) != 2 {
		t.Errorf("Events.Emit count = %d, want 2", len(manifest.Events.Emit))
	}
	expectedEmit := []string{"notification.sent", "alert.triggered"}
	for i, v := range expectedEmit {
		if i < len(manifest.Events.Emit) && manifest.Events.Emit[i] != v {
			t.Errorf("Events.Emit[%d] = %q, want %q", i, manifest.Events.Emit[i], v)
		}
	}
}

func TestManifestParser_Parse_EmptyEventsSection(t *testing.T) {
	parser := NewManifestParser()
	yamlContent := `
name: no-events-plugin
version: 1.0.0
awf_version: ">=0.4.0"
capabilities:
  - operations
events:
  subscribe: []
  emit: []
`
	reader := strings.NewReader(yamlContent)

	manifest, err := parser.Parse(reader)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if manifest == nil {
		t.Fatal("Parse() returned nil manifest")
	}

	if len(manifest.Events.Subscribe) != 0 {
		t.Errorf("Events.Subscribe count = %d, want 0", len(manifest.Events.Subscribe))
	}
	if len(manifest.Events.Emit) != 0 {
		t.Errorf("Events.Emit count = %d, want 0", len(manifest.Events.Emit))
	}
}

type manifestParserTestEntryPoint struct {
	name  string
	parse func(t *testing.T, parser *ManifestParser, content string) (*pluginmodel.Manifest, string, error)
}

func manifestParserTestEntryPoints() []manifestParserTestEntryPoint {
	return []manifestParserTestEntryPoint{
		{
			name: "reader",
			parse: func(
				t *testing.T,
				parser *ManifestParser,
				content string,
			) (*pluginmodel.Manifest, string, error) {
				t.Helper()
				manifest, err := parser.Parse(strings.NewReader(content))
				return manifest, "<reader>", err
			},
		},
		{
			name: "file",
			parse: func(
				t *testing.T,
				parser *ManifestParser,
				content string,
			) (*pluginmodel.Manifest, string, error) {
				t.Helper()
				path := filepath.Join(t.TempDir(), "plugin.yaml")
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatalf("write manifest: %v", err)
				}
				manifest, err := parser.ParseFile(path)
				return manifest, path, err
			},
		},
	}
}

//nolint:gocognit // Contract table verifies mapping, error chaining, field paths, and redaction together.
func TestManifestParserParsesDelegationPermissions(t *testing.T) {
	const (
		malformedRule       = "awf-plugin-target."
		missingCapability   = "awf-plugin-target.secret-operation"
		configFieldSentinel = "secret-config-field"
		configTypeSentinel  = "secret-config-type"
		manifestSentinel    = "secret-manifest-body"
		fieldTypeSentinel   = "secret-not-an-allow-list"
	)

	_, malformedCause := pluginmodel.ParseQualifiedOperation(malformedRule)
	if malformedCause == nil {
		t.Fatal("malformed qualified operation unexpectedly parsed")
	}

	tests := []struct {
		name          string
		yaml          string
		wantField     string
		wantRules     []pluginmodel.QualifiedOperation
		wantCause     error
		forbiddenText []string
	}{
		{
			name: "valid exact and nested rules",
			yaml: `
name: awf-plugin-caller
version: 1.2.3
awf_version: ">=0.4.0"
capabilities:
  - delegation
delegation:
  allow:
    - awf-plugin-target.lookup
    - awf-plugin-target.nested.operation
`,
			wantRules: []pluginmodel.QualifiedOperation{
				{Plugin: "awf-plugin-target", Operation: "lookup"},
				{Plugin: "awf-plugin-target", Operation: "nested.operation"},
			},
		},
		{
			name: "malformed qualified rule",
			yaml: `
name: awf-plugin-caller
version: 1.2.3
awf_version: ">=0.4.0"
description: secret-manifest-body
capabilities:
  - delegation
delegation:
  allow:
    - awf-plugin-target.
`,
			wantField:     "delegation.allow[0]",
			wantCause:     malformedCause,
			forbiddenText: []string{malformedRule, manifestSentinel},
		},
		{
			name: "allow rule without delegation capability",
			yaml: `
name: awf-plugin-caller
version: 1.2.3
awf_version: ">=0.4.0"
description: secret-manifest-body
capabilities:
  - operations
delegation:
  allow:
    - awf-plugin-target.secret-operation
`,
			wantField:     "delegation.allow",
			forbiddenText: []string{missingCapability, manifestSentinel},
		},
		{
			name: "unrelated domain validation failure",
			yaml: `
name: awf-plugin-caller
version: 1.2.3
awf_version: ">=0.4.0"
description: secret-manifest-body
capabilities:
  - delegation
delegation:
  allow:
    - awf-plugin-target.lookup
config:
  secret-config-field:
    type: secret-config-type
    default: secret-config-value
`,
			wantField:     "manifest",
			forbiddenText: []string{configFieldSentinel, configTypeSentinel, "secret-config-value", manifestSentinel},
		},
		{
			name: "delegation allow field has the wrong type",
			yaml: `
name: awf-plugin-caller
version: 1.2.3
awf_version: ">=0.4.0"
capabilities:
  - delegation
delegation:
  allow: secret-not-an-allow-list
`,
			wantField:     "delegation.allow",
			forbiddenText: []string{fieldTypeSentinel},
		},
	}

	for _, entryPoint := range manifestParserTestEntryPoints() {
		t.Run(entryPoint.name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					manifest, source, err := entryPoint.parse(t, NewManifestParser(), tt.yaml)
					if tt.wantField == "" {
						if err != nil {
							t.Fatalf("parse delegation manifest: %v", err)
						}
						if manifest == nil {
							t.Fatal("parse delegation manifest returned nil")
						}
						if !manifest.HasCapability(pluginmodel.CapabilityDelegation) {
							t.Error("delegation capability was not mapped")
						}
						if !reflect.DeepEqual(manifest.Delegation.Allow, tt.wantRules) {
							t.Errorf("Delegation.Allow = %#v, want %#v", manifest.Delegation.Allow, tt.wantRules)
						}
						for _, rule := range tt.wantRules {
							if !manifest.AllowsDelegation(rule) {
								t.Errorf("mapped manifest denies exact rule %q", rule.String())
							}
						}
						return
					}

					if err == nil {
						t.Fatal("parse delegation manifest error = nil")
					}
					if manifest != nil {
						t.Errorf("parse delegation manifest = %#v, want nil", manifest)
					}

					var parseErr *ManifestParseError
					if !errors.As(err, &parseErr) {
						t.Fatalf("error type = %T, want *ManifestParseError", err)
					}
					if parseErr.File != source {
						t.Errorf("ManifestParseError.File = %q, want %q", parseErr.File, source)
					}
					if parseErr.Field != tt.wantField {
						t.Errorf("ManifestParseError.Field = %q, want %q", parseErr.Field, tt.wantField)
					}
					if parseErr.Cause == nil {
						t.Fatal("ManifestParseError.Cause = nil")
					}

					var safeCause interface{ Unwrap() error }
					if !errors.As(parseErr.Cause, &safeCause) {
						t.Fatalf("ManifestParseError.Cause type = %T, want redacting cause with Unwrap", parseErr.Cause)
					}
					originalCause := safeCause.Unwrap()
					if originalCause == nil {
						t.Fatal("redacting cause does not preserve the original error")
					}
					if !errors.Is(parseErr.Cause, originalCause) {
						t.Error("original error is not reachable through the redacting cause")
					}
					if tt.wantCause != nil && !errors.Is(parseErr.Cause, tt.wantCause) {
						t.Errorf("cause does not preserve %v", tt.wantCause)
					}

					diagnostics := map[string]string{
						"Error()":       err.Error(),
						"Message":       parseErr.Message,
						"Cause.Error()": parseErr.Cause.Error(),
					}
					for _, forbidden := range tt.forbiddenText {
						for diagnostic, text := range diagnostics {
							if strings.Contains(text, forbidden) {
								t.Errorf("%s exposes forbidden manifest text %q: %q", diagnostic, forbidden, text)
							}
						}
					}
				})
			}
		})
	}
}

//nolint:gocognit // Compatibility table asserts every legacy field through both parser entry points.
func TestManifestParserPreservesLegacyManifestWithoutDelegation(t *testing.T) {
	const legacyManifestTemplate = `
name: awf-plugin-legacy
version: 2.3.4
description: Legacy plugin
awf_version: ">=0.4.0"
author: Legacy Author
license: Apache-2.0
homepage: https://example.invalid/legacy
capabilities:
  - operations
  - events
%s
config:
  endpoint:
    type: string
    required: true
    default: https://example.invalid/api
    description: API endpoint
    enum:
      - https://example.invalid/api
events:
  subscribe:
    - workflow.started
  emit:
    - legacy.completed
%s
`

	target := pluginmodel.QualifiedOperation{Plugin: "awf-plugin-target", Operation: "lookup"}
	tests := []struct {
		name               string
		capabilityYAML     string
		delegationYAML     string
		wantCapabilities   []string
		wantDelegationFlag bool
	}{
		{
			name:             "omitted delegation section",
			wantCapabilities: []string{pluginmodel.CapabilityOperations, pluginmodel.CapabilityEvents},
		},
		{
			name:               "explicit empty allow list",
			capabilityYAML:     "  - delegation",
			delegationYAML:     "delegation:\n  allow: []",
			wantCapabilities:   []string{pluginmodel.CapabilityOperations, pluginmodel.CapabilityEvents, pluginmodel.CapabilityDelegation},
			wantDelegationFlag: true,
		},
	}

	for _, entryPoint := range manifestParserTestEntryPoints() {
		t.Run(entryPoint.name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					yamlContent := fmt.Sprintf(legacyManifestTemplate, tt.capabilityYAML, tt.delegationYAML)
					manifest, _, err := entryPoint.parse(t, NewManifestParser(), yamlContent)
					if err != nil {
						t.Fatalf("parse legacy manifest: %v", err)
					}
					if manifest == nil {
						t.Fatal("parse legacy manifest returned nil")
					}

					legacyFields := *manifest
					legacyFields.Delegation = pluginmodel.ManifestDelegation{}
					wantLegacyFields := pluginmodel.Manifest{
						Name:         "awf-plugin-legacy",
						Version:      "2.3.4",
						Description:  "Legacy plugin",
						AWFVersion:   ">=0.4.0",
						Author:       "Legacy Author",
						License:      "Apache-2.0",
						Homepage:     "https://example.invalid/legacy",
						Capabilities: tt.wantCapabilities,
						Config: map[string]pluginmodel.ConfigField{
							"endpoint": {
								Type:        pluginmodel.ConfigTypeString,
								Required:    true,
								Default:     "https://example.invalid/api",
								Description: "API endpoint",
								Enum:        []string{"https://example.invalid/api"},
							},
						},
						Events: pluginmodel.ManifestEvents{
							Subscribe: []string{"workflow.started"},
							Emit:      []string{"legacy.completed"},
						},
					}
					if !reflect.DeepEqual(legacyFields, wantLegacyFields) {
						t.Errorf("legacy manifest fields = %#v, want %#v", legacyFields, wantLegacyFields)
					}
					if manifest.HasCapability(pluginmodel.CapabilityDelegation) != tt.wantDelegationFlag {
						t.Errorf("delegation capability = %t, want %t", manifest.HasCapability(pluginmodel.CapabilityDelegation), tt.wantDelegationFlag)
					}
					if len(manifest.Delegation.Allow) != 0 {
						t.Errorf("Delegation.Allow = %#v, want empty", manifest.Delegation.Allow)
					}
					if manifest.AllowsDelegation(target) {
						t.Errorf("legacy manifest unexpectedly allows %q", target.String())
					}
				})
			}
		})
	}
}

func TestManifestParser_ParseFile_ValidFull_NoGoroutineLeaks(t *testing.T) {
	parser := NewManifestParser()
	path := filepath.Join(fixturesPath, "valid-full", "plugin.yaml")

	// Record initial goroutine count
	runtime.GC()
	initialGoroutines := runtime.NumGoroutine()

	// Parse the manifest multiple times
	for i := 0; i < 10; i++ {
		manifest, err := parser.ParseFile(path)
		if err != nil {
			t.Fatalf("ParseFile() iteration %d error = %v", i, err)
		}
		if manifest == nil {
			t.Fatalf("ParseFile() iteration %d returned nil", i)
		}
	}

	// Record final goroutine count after parsing
	runtime.GC()
	finalGoroutines := runtime.NumGoroutine()

	// Allow for minor fluctuations (±1 goroutine is acceptable)
	if finalGoroutines > initialGoroutines+1 {
		t.Errorf("goroutine leak detected: initial = %d, final = %d, diff = %d",
			initialGoroutines, finalGoroutines, finalGoroutines-initialGoroutines)
	}
}

// pluginNames are the fixture directory names that need real plugin binaries for Init() tests.
var pluginNames = []string{"valid-simple", "valid-full", "schema-metadata"}

// TestMain enables the test binary to act as a plugin subprocess when invoked by go-plugin,
// and installs test plugin binaries at fixture paths before running tests.
//
// go-plugin sets AWF_PLUGIN=awf-plugin-v1 (HandshakeConfig.MagicCookieKey=Value) in the child
// process environment. When the test binary detects this, it serves as a plugin instead of running tests.
func TestMain(m *testing.M) {
	// If go-plugin launched us as a plugin subprocess, serve as a minimal test plugin.
	if os.Getenv("AWF_PLUGIN") == "awf-plugin-v1" {
		sdk.Serve(&sdk.BasePlugin{PluginName: "test", PluginVersion: "1.0.0"})
		return
	}

	// Install the test binary at fixture paths so Init() can spawn plugin processes.
	binary, err := os.Executable()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "TestMain: cannot find test binary: %v\n", err)
		os.Exit(1)
	}

	var installed []string
	for _, name := range pluginNames {
		dst := filepath.Join(fixturesPath, name, "awf-plugin-"+name)
		if copyErr := copyTestBinary(binary, dst); copyErr != nil {
			_, _ = fmt.Fprintf(os.Stderr, "TestMain: cannot install test plugin binary: %v\n", copyErr)
			os.Exit(1)
		}
		installed = append(installed, dst)
	}

	code := m.Run()

	for _, dst := range installed {
		_ = os.Remove(dst)
	}

	os.Exit(code)
}

// copyTestBinary copies src to dst with executable permissions using atomic rename.
// Atomic rename avoids "text file busy" errors when dst is still in use by a previous test run.
func copyTestBinary(src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // controlled path: test binary location
	if err != nil {
		return err
	}
	defer in.Close()

	// Write to a temp file in the same directory, then rename atomically.
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".awf-plugin-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()

	if err := tmp.Chmod(0o755); err != nil { //nolint:gosec // test fixture permissions
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}

	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}

	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}

	// Rename replaces the old inode atomically; previous processes keep the old inode open.
	return os.Rename(tmpName, dst)
}
