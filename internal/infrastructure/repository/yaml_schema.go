package repository

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/domain/workflow"
	githuboperations "github.com/awf-project/cli/plugins/github"
	httpoperations "github.com/awf-project/cli/plugins/http"
	notifyoperations "github.com/awf-project/cli/plugins/notify"
	"gopkg.in/yaml.v3"
)

//go:embed schema_artifacts/awf.workflow-*.json
var embeddedWorkflowSchemas embed.FS

type (
	EmbeddedSchemaCatalogue       struct{ artifacts []schema.Artifact }
	YAMLWorkflowSchemaInterpreter struct{}
)

type GeneratedExample struct {
	Name          string
	WorkflowYAML  []byte
	ExpectedValid bool
}

type workflowSchemaDocument struct {
	Fields     []workflowFieldDescriptor     `json:"fields"`
	Operations []workflowOperationDescriptor `json:"operations"`
	Examples   []workflowExampleDescriptor   `json:"examples"`
}

type workflowFieldDescriptor struct {
	Path        string   `json:"path"`
	Type        string   `json:"type"`
	Required    bool     `json:"required"`
	Description string   `json:"description"`
	Constraints []string `json:"constraints"`
	Enum        []string `json:"enum"`
	Excludes    []string `json:"excludes"`
	Examples    []any    `json:"examples"`
	Deprecated  bool     `json:"deprecated"`
	Default     any      `json:"default,omitempty"`
	Replacement string   `json:"replacement,omitempty"`
	Items       any      `json:"items,omitempty"`
	Properties  []string `json:"properties,omitempty"`
}

type workflowOperationDescriptor struct {
	Name        string                             `json:"name"`
	Description string                             `json:"description"`
	Inputs      map[string]pluginmodel.InputSchema `json:"inputs"`
	Outputs     []pluginmodel.OutputSchema         `json:"outputs"`
}

type workflowExampleDescriptor struct {
	Name          string `json:"name"`
	WorkflowYAML  string `json:"workflow_yaml"`
	ExpectedValid bool   `json:"expected_valid"`
}

var (
	_ ports.SchemaCatalogue           = (*EmbeddedSchemaCatalogue)(nil)
	_ ports.WorkflowSchemaInterpreter = (*YAMLWorkflowSchemaInterpreter)(nil)
)

// NewEmbeddedSchemaCatalogue combines frozen historical releases with the
// current schema generated from this build's YAML types and built-in operations.
func NewEmbeddedSchemaCatalogue(_ string) (*EmbeddedSchemaCatalogue, error) {
	epochs := schema.NewCompatibilityPolicy().Epochs()
	artifacts := make([]schema.Artifact, 0, len(epochs))
	for i := range epochs[:len(epochs)-1] {
		epoch := &epochs[i]
		path := "schema_artifacts/awf.workflow-" + epoch.Schema.Version.String() + ".json"
		content, err := embeddedWorkflowSchemas.ReadFile(path)
		if err != nil {
			return nil, embeddedSchemaError(epoch.Schema, err)
		}
		artifact, err := schema.NewArtifact(epoch.Schema, epoch.MaxCLI.String(), content)
		if err != nil {
			return nil, embeddedSchemaError(epoch.Schema, err)
		}
		var document workflowSchemaDocument
		if err := json.Unmarshal(artifact.Content, &document); err != nil {
			return nil, embeddedSchemaError(epoch.Schema, err)
		}
		artifacts = append(artifacts, artifact)
	}
	current, _, err := generateWorkflowSchema(&epochs[len(epochs)-1])
	if err != nil {
		return nil, err
	}
	return &EmbeddedSchemaCatalogue{artifacts: append(artifacts, current)}, nil
}

func (c *EmbeddedSchemaCatalogue) ListSchemas(ctx context.Context) ([]schema.Artifact, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("list embedded workflow schemas: %w", err)
	}
	result := make([]schema.Artifact, len(c.artifacts))
	for i := range c.artifacts {
		result[i] = cloneSchemaArtifact(&c.artifacts[i])
	}
	return result, nil
}

func (c *EmbeddedSchemaCatalogue) GetSchema(ctx context.Context, reference schema.Reference) (schema.Artifact, error) {
	if err := ctx.Err(); err != nil {
		return schema.Artifact{}, fmt.Errorf("get embedded workflow schema: %w", err)
	}
	for i := range c.artifacts {
		if c.artifacts[i].Reference == reference {
			return cloneSchemaArtifact(&c.artifacts[i]), nil
		}
	}
	supported := make([]schema.Reference, len(c.artifacts))
	for i := range c.artifacts {
		supported[i] = c.artifacts[i].Reference
	}
	cause := &schema.UnsupportedVersionError{Reference: reference, Supported: supported}
	return schema.Artifact{}, domainerrors.NewUserError(
		domainerrors.ErrorCodeUserSchemaUnsupportedVersion, cause.Error(),
		map[string]any{"schema": reference.String()}, cause,
	)
}

func NewYAMLWorkflowSchemaInterpreter() *YAMLWorkflowSchemaInterpreter {
	return &YAMLWorkflowSchemaInterpreter{}
}

func (i *YAMLWorkflowSchemaInterpreter) ValidateAndDecodeWorkflow(
	ctx context.Context,
	//nolint:gocritic // The frozen WorkflowSchemaInterpreter port passes Artifact by value.
	artifact schema.Artifact,
	path string,
	source []byte,
) (*workflow.Workflow, []schema.Diagnostic, error) {
	if err := ctx.Err(); err != nil {
		return (*workflow.Workflow)(nil), []schema.Diagnostic(nil),
			fmt.Errorf("decode workflow with embedded schema: %w", err)
	}
	if err := artifact.VerifyDigest(); err != nil {
		return (*workflow.Workflow)(nil), []schema.Diagnostic(nil), embeddedSchemaError(artifact.Reference, err)
	}
	var document workflowSchemaDocument
	if err := json.Unmarshal(artifact.Content, &document); err != nil {
		return (*workflow.Workflow)(nil), []schema.Diagnostic(nil), embeddedSchemaError(artifact.Reference, err)
	}
	var generic map[string]any
	if err := yaml.Unmarshal(source, &generic); err != nil {
		return (*workflow.Workflow)(nil), []schema.Diagnostic(nil), WrapParseError(path, err).ToStructuredError()
	}
	diagnostics := validateSourceAgainstArtifact(document, generic)
	if len(diagnostics) > 0 {
		return nil, diagnostics, nil
	}
	var raw yamlWorkflow
	if err := yaml.Unmarshal(source, &raw); err != nil {
		return (*workflow.Workflow)(nil), []schema.Diagnostic(nil), WrapParseError(path, err).ToStructuredError()
	}
	if err := (&YAMLRepository{}).parseStates(source, &raw); err != nil {
		return (*workflow.Workflow)(nil), []schema.Diagnostic(nil), WrapParseError(path, err).ToStructuredError()
	}
	applyHistoricalSchemaSemantics(artifact.Reference.Version.String(), document.Fields, generic, &raw)
	decoded, err := mapToDomain(path, &raw)
	if err != nil {
		var parseErr *ParseError
		if errors.As(err, &parseErr) {
			return (*workflow.Workflow)(nil), []schema.Diagnostic(nil), parseErr.ToStructuredError()
		}
		return (*workflow.Workflow)(nil), []schema.Diagnostic(nil), domainerrors.NewWorkflowError(
			domainerrors.ErrorCodeWorkflowParseYAMLSyntax, err.Error(),
			map[string]any{"file": path}, err,
		)
	}
	return decoded, nil, nil
}

// GenerateCurrentWorkflowSchema uses the most recent CLI compatibility epoch.
// The public digest covers the generated core alone, independent of installed plugins.
func GenerateCurrentWorkflowSchema() (schema.Artifact, []GeneratedExample, error) {
	epochs := schema.NewCompatibilityPolicy().Epochs()
	return generateWorkflowSchema(&epochs[len(epochs)-1])
}

func generateWorkflowSchema(epoch *schema.CompatibilityEpoch) (schema.Artifact, []GeneratedExample, error) {
	examples := generatedWorkflowExamples()
	document := currentWorkflowSchemaDocument(examples)
	content, err := json.Marshal(document)
	if err != nil {
		return schema.Artifact{}, nil, fmt.Errorf("marshal generated workflow schema: %w", err)
	}
	generated, err := schema.NewArtifact(epoch.Schema, epoch.MaxCLI.String(), content)
	if err != nil {
		return schema.Artifact{}, nil, err
	}
	return generated, examples, nil
}

func currentWorkflowSchemaDocument(examples []GeneratedExample) workflowSchemaDocument {
	document := workflowSchemaDocument{
		Fields: generateCurrentFieldDescriptors(), Operations: generateBuiltinOperationDescriptors(),
		Examples: make([]workflowExampleDescriptor, len(examples)),
	}
	for i := range examples {
		document.Examples[i] = workflowExampleDescriptor{
			Name: examples[i].Name, WorkflowYAML: string(examples[i].WorkflowYAML), ExpectedValid: examples[i].ExpectedValid,
		}
	}
	sort.Slice(document.Examples, func(i, j int) bool { return document.Examples[i].Name < document.Examples[j].Name })
	return document
}

func generatedWorkflowExamples() []GeneratedExample {
	examples := []GeneratedExample{
		{Name: "invalid-undefined-input", WorkflowYAML: []byte("name: invalid-undefined-input\nstates:\n  initial: ask\n  ask:\n    type: agent\n    provider: codex\n    prompt: '{{inputs.missing}}'\n    on_success: done\n  done:\n    type: terminal\n    status: success\n"), ExpectedValid: false},
		{Name: "valid-all-execution-forms", WorkflowYAML: []byte(`name: valid-all-execution-forms
inputs:
  - name: message
    type: string
    default: synthetic message
states:
  initial: prepare
  prepare:
    type: step
    command: echo synthetic
    on_success: ask
    on_failure:
      status: failure
      message: synthetic failure
  ask:
    type: agent
    provider: codex
    prompt: '{{inputs.message}}'
    output_format: text
    on_success: fanout
  fanout:
    type: parallel
    parallel: [invoke, child]
    strategy: all_succeed
    on_success: iterate
  invoke:
    type: operation
    operation: synthetic.inspect
    on_success: iterate
  child:
    type: call_workflow
    workflow: synthetic-child
    on_success: iterate
  iterate:
    type: for_each
    items: [synthetic]
    body: [body_step]
    on_complete: poll
  body_step:
    type: command
    command: echo synthetic-body
    on_success: done
  poll:
    type: while
    while: "false"
    body: [body_step]
    on_complete: done
  done:
    type: terminal
    status: success
`), ExpectedValid: true},
	}
	sort.Slice(examples, func(i, j int) bool { return examples[i].Name < examples[j].Name })
	return examples
}

func generateCurrentFieldDescriptors() []workflowFieldDescriptor {
	descriptors := make([]workflowFieldDescriptor, 0, 100)
	collectYAMLFieldDescriptors(reflect.TypeOf(yamlWorkflow{}), "", &descriptors)
	collectYAMLFieldDescriptors(reflect.TypeOf(yamlStep{}), "states.*", &descriptors)
	for i := range descriptors {
		descriptors[i].Required = descriptors[i].Path == "name" || descriptors[i].Path == "states.initial"
		applyAuthoritativeDescriptorMetadata(&descriptors[i])
	}
	sort.Slice(descriptors, func(i, j int) bool { return descriptors[i].Path < descriptors[j].Path })
	return deduplicateFieldDescriptors(descriptors)
}

func applyAuthoritativeDescriptorMetadata(descriptor *workflowFieldDescriptor) {
	switch descriptor.Path {
	case "states.*.type":
		descriptor.Constraints = []string{"builtin step type or qualified plugin step type"}
		descriptor.Examples = []any{"command", "agent", "terminal"}
	case "states.*.strategy":
		descriptor.Enum = []string{"all_succeed", "any_succeed", "best_effort"}
	case "states.*.status":
		descriptor.Enum = []string{"failure", "success"}
	case "states.*.mode":
		descriptor.Enum = []string{"conversation", "single"}
	case "states.*.output_format":
		descriptor.Enum = []string{"json", "text"}
	case "states.*.retry.backoff":
		descriptor.Enum = []string{"constant", "exponential", "linear"}
	case "states.*.retry.max_attempts":
		descriptor.Constraints = []string{"min=1"}
	case "states.*.retry.jitter":
		descriptor.Constraints = []string{"min=0", "max=1"}
	case "states.*.retry.multiplier", "states.*.timeout":
		descriptor.Constraints = []string{"min=0"}
	case "states.*.max_iterations":
		descriptor.Constraints = []string{"min=0", "max=10000"}
	case "states.*.prompt":
		descriptor.Excludes = []string{"states.*.prompt_file"}
	case "states.*.prompt_file":
		descriptor.Excludes = []string{"states.*.prompt"}
	}
}

func collectYAMLFieldDescriptors(typ reflect.Type, prefix string, descriptors *[]workflowFieldDescriptor) {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct {
		return
	}
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		tag := strings.Split(field.Tag.Get("yaml"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		path := tag
		if prefix != "" {
			path = prefix + "." + tag
		}
		fieldType := field.Type
		descriptor := newFieldDescriptor(path, schemaType(fieldType))
		if fieldType.Kind() == reflect.Slice || fieldType.Kind() == reflect.Array {
			descriptor.Items = schemaType(fieldType.Elem())
		}
		*descriptors = append(*descriptors, descriptor)
		base := fieldType
		for base.Kind() == reflect.Pointer || base.Kind() == reflect.Slice || base.Kind() == reflect.Array {
			base = base.Elem()
		}
		switch base.Kind() {
		case reflect.Struct:
			nestedPrefix := path
			if fieldType.Kind() == reflect.Slice || fieldType.Kind() == reflect.Array {
				nestedPrefix += ".*"
			}
			collectYAMLFieldDescriptors(base, nestedPrefix, descriptors)
		case reflect.Map:
			*descriptors = append(*descriptors, newFieldDescriptor(path+".*", schemaType(base.Elem())))
		default:
			// Scalar and interface fields have no nested YAML descriptors.
		}
	}
}

func newFieldDescriptor(path, fieldType string) workflowFieldDescriptor {
	return workflowFieldDescriptor{
		Path: path, Type: fieldType, Description: "Workflow field " + path + ".",
		Constraints: []string{}, Enum: []string{}, Excludes: []string{}, Examples: []any{}, Deprecated: false,
	}
}

func schemaType(typ reflect.Type) string {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "integer"
	case reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Slice, reflect.Array:
		return "array"
	case reflect.Map, reflect.Struct:
		return "object"
	case reflect.Interface:
		return "any"
	default:
		return "string"
	}
}

func deduplicateFieldDescriptors(fields []workflowFieldDescriptor) []workflowFieldDescriptor {
	result := fields[:0]
	for i := range fields {
		if len(result) == 0 || result[len(result)-1].Path != fields[i].Path {
			result = append(result, fields[i])
		}
	}
	return result
}

func generateBuiltinOperationDescriptors() []workflowOperationDescriptor {
	operations := slices.Concat(
		githuboperations.AllOperations(),
		notifyoperations.AllOperations(),
		httpoperations.AllOperations(),
	)
	result := make([]workflowOperationDescriptor, 0, len(operations))
	for i := range operations {
		outputs := slices.Clone(operations[i].OutputSchemas)
		if len(outputs) == 0 {
			outputs = make([]pluginmodel.OutputSchema, len(operations[i].Outputs))
			for j := range operations[i].Outputs {
				outputs[j] = pluginmodel.OutputSchema{Name: operations[i].Outputs[j], Type: pluginmodel.InputTypeString}
			}
		}
		result = append(result, workflowOperationDescriptor{
			Name: operations[i].Name, Description: operations[i].Description, Inputs: operations[i].Inputs, Outputs: outputs,
		})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

func validateSourceAgainstArtifact(document workflowSchemaDocument, source map[string]any) []schema.Diagnostic {
	available := make(map[string]workflowFieldDescriptor, len(document.Fields))
	for i := range document.Fields {
		available[document.Fields[i].Path] = document.Fields[i]
	}
	diagnostics := make([]schema.Diagnostic, 0)
	validateUnavailableFields(available, source, "", &diagnostics)
	states, ok := source["states"].(map[string]any)
	if !ok {
		states = map[string]any{}
	}
	for name, rawState := range states {
		if name == "initial" {
			continue
		}
		if state, ok := rawState.(map[string]any); ok {
			validateStateDescriptorRules(available, state, "states.*", &diagnostics)
			validateUndefinedInputReferences(source, state, "states.*", &diagnostics)
			if _, hasPrompt := state["prompt"]; hasPrompt {
				if _, hasPromptFile := state["prompt_file"]; hasPromptFile {
					diagnostics = append(diagnostics, schemaDiagnostic(
						"states.*.prompt_file", "schema_mutually_exclusive_fields",
						"prompt and prompt_file cannot be used together",
					))
				}
			}
		}
	}
	sort.Slice(diagnostics, func(i, j int) bool {
		if diagnostics[i].Path != diagnostics[j].Path {
			return diagnostics[i].Path < diagnostics[j].Path
		}
		return diagnostics[i].Code < diagnostics[j].Code
	})
	return diagnostics
}

func validateStateDescriptorRules(
	available map[string]workflowFieldDescriptor,
	values map[string]any,
	prefix string,
	diagnostics *[]schema.Diagnostic,
) {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		path := prefix + "." + key
		value := values[key]
		descriptor, present := available[path]
		if present {
			validateDescriptorEnum(&descriptor, value, diagnostics)
			validateDescriptorConstraints(&descriptor, value, diagnostics)
		}
		if nested, ok := value.(map[string]any); ok {
			validateStateDescriptorRules(available, nested, path, diagnostics)
		}
	}
}

func validateDescriptorEnum(
	descriptor *workflowFieldDescriptor,
	value any,
	diagnostics *[]schema.Diagnostic,
) {
	if len(descriptor.Enum) == 0 {
		return
	}
	text, ok := value.(string)
	if ok && slices.Contains(descriptor.Enum, text) {
		return
	}
	*diagnostics = append(*diagnostics, schemaDiagnostic(
		descriptor.Path, "schema_enum", "value is not one of the values allowed by the selected schema",
	))
}

func validateDescriptorConstraints(
	descriptor *workflowFieldDescriptor,
	value any,
	diagnostics *[]schema.Diagnostic,
) {
	number, ok := schemaNumber(value)
	if !ok {
		return
	}
	for _, constraint := range descriptor.Constraints {
		bound, parseErr := parseSchemaNumericConstraint(constraint)
		if parseErr != nil {
			continue
		}
		violates := strings.HasPrefix(constraint, "min=") && number < bound
		violates = violates || strings.HasPrefix(constraint, "max=") && number > bound
		if violates {
			*diagnostics = append(*diagnostics, schemaDiagnostic(
				descriptor.Path, "schema_constraint", "value violates a constraint in the selected schema",
			))
			return
		}
	}
}

func schemaNumber(value any) (float64, bool) {
	switch typed := value.(type) {
	case int:
		return float64(typed), true
	case float64:
		return typed, true
	default:
		return 0, false
	}
}

func parseSchemaNumericConstraint(constraint string) (float64, error) {
	_, raw, found := strings.Cut(constraint, "=")
	if !found {
		return 0, fmt.Errorf("constraint has no bound")
	}
	bound, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("parse schema constraint bound: %w", err)
	}
	return bound, nil
}

func validateUndefinedInputReferences(
	source map[string]any,
	values map[string]any,
	prefix string,
	diagnostics *[]schema.Diagnostic,
) {
	declared := make(map[string]struct{})
	if inputs, ok := source["inputs"].([]any); ok {
		for _, input := range inputs {
			if definition, ok := input.(map[string]any); ok {
				if name, ok := definition["name"].(string); ok {
					declared[name] = struct{}{}
				}
			}
		}
	}
	for key, value := range values {
		path := prefix + "." + key
		switch typed := value.(type) {
		case map[string]any:
			validateUndefinedInputReferences(source, typed, path, diagnostics)
		case string:
			const marker = "{{inputs."
			remaining := typed
			for {
				index := strings.Index(remaining, marker)
				if index < 0 {
					break
				}
				remaining = remaining[index+len(marker):]
				end := strings.Index(remaining, "}}")
				if end < 0 {
					break
				}
				name := strings.TrimSpace(remaining[:end])
				if _, ok := declared[name]; !ok {
					*diagnostics = append(*diagnostics, schemaDiagnostic(path, "schema_undefined_input", "template references an undefined input"))
				}
				remaining = remaining[end+2:]
			}
		}
	}
}

func validateUnavailableFields(
	available map[string]workflowFieldDescriptor,
	values map[string]any,
	prefix string,
	diagnostics *[]schema.Diagnostic,
) {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		value := values[key]
		canonicalPath, present := resolveAvailablePath(available, path)
		if !present {
			*diagnostics = append(*diagnostics, schemaDiagnostic(path, "schema_field_unavailable", "field is unavailable in the selected schema"))
			continue
		}
		if descriptor, ok := available[canonicalPath]; ok && descriptor.Type == "any" {
			continue
		}
		switch nested := value.(type) {
		case map[string]any:
			if canonicalPath == "states.*.on_failure" {
				validateInlineOutcome(available, nested, diagnostics)
				continue
			}
			validateUnavailableFields(available, nested, canonicalPath, diagnostics)
		case []any:
			validateUnavailableCollectionFields(available, nested, canonicalPath, diagnostics)
		}
	}
}

func validateUnavailableCollectionFields(
	available map[string]workflowFieldDescriptor,
	values []any,
	prefix string,
	diagnostics *[]schema.Diagnostic,
) {
	itemPath := prefix + ".*"
	canonicalPath, present := resolveAvailablePath(available, itemPath)
	if !present {
		return
	}
	for _, value := range values {
		switch nested := value.(type) {
		case map[string]any:
			validateUnavailableFields(available, nested, canonicalPath, diagnostics)
		case []any:
			validateUnavailableCollectionFields(available, nested, canonicalPath, diagnostics)
		}
	}
}

func validateInlineOutcome(
	available map[string]workflowFieldDescriptor,
	inline map[string]any,
	diagnostics *[]schema.Diagnostic,
) {
	if status, present := inline["status"]; present {
		descriptor, ok := available["states.*.status"]
		if ok {
			descriptor.Path = "states.*.on_failure.status"
			validateDescriptorEnum(&descriptor, status, diagnostics)
		}
	}
}

func resolveAvailablePath(available map[string]workflowFieldDescriptor, path string) (string, bool) {
	if descriptor, ok := available[path]; ok && !slices.Contains(descriptor.Excludes, "unavailable") {
		return path, true
	}
	candidates := make([]string, 0)
	for candidate := range available {
		if slices.Contains(available[candidate].Excludes, "unavailable") {
			continue
		}
		if wildcardPathMatch(candidate, path) {
			candidates = append(candidates, candidate)
			continue
		}
		if canonicalPrefix, ok := artifactPathPrefix(candidate, path); ok {
			candidates = append(candidates, canonicalPrefix)
		}
	}
	if len(candidates) == 0 {
		return "", false
	}
	sort.Strings(candidates)
	return candidates[0], true
}

func artifactPathPrefix(candidate, path string) (string, bool) {
	candidateParts, pathParts := strings.Split(candidate, "."), strings.Split(path, ".")
	if len(candidateParts) <= len(pathParts) {
		return "", false
	}
	for i := range pathParts {
		if candidateParts[i] != "*" && candidateParts[i] != pathParts[i] {
			return "", false
		}
	}
	return strings.Join(candidateParts[:len(pathParts)], "."), true
}

func wildcardPathMatch(pattern, path string) bool {
	patternParts, pathParts := strings.Split(pattern, "."), strings.Split(path, ".")
	if len(patternParts) != len(pathParts) {
		return false
	}
	for i := range patternParts {
		if patternParts[i] != "*" && patternParts[i] != pathParts[i] {
			return false
		}
	}
	return true
}

func schemaDiagnostic(path, code, message string) schema.Diagnostic {
	return schema.Diagnostic{Path: path, Severity: schema.SeverityError, Code: schema.DiagnosticCode(code), Message: message}
}

func applyHistoricalSchemaSemantics(version string, fields []workflowFieldDescriptor, source map[string]any, raw *yamlWorkflow) {
	// Only schemas that declare a timeout default should apply it to omitted values.
	var timeoutDefault string
	for i := range fields {
		if fields[i].Path == "states.*.timeout" && fields[i].Default != nil {
			timeoutDefault = fmt.Sprint(fields[i].Default)
			break
		}
	}
	states, ok := source["states"].(map[string]any)
	if !ok {
		states = map[string]any{}
	}
	for name := range raw.States.Steps {
		step := raw.States.Steps[name]
		stateSource, ok := states[name].(map[string]any)
		if !ok {
			stateSource = map[string]any{}
		}
		if version == "1.0.0" && step.Prompt == "" {
			if legacyPrompt, ok := stateSource["initial_prompt"].(string); ok {
				step.Prompt = legacyPrompt
			}
		}
		if timeoutDefault != "" && (step.Type == "agent" || step.Type == "call_workflow") {
			if _, present := stateSource["timeout"]; !present {
				step.Timeout = timeoutDefault
			}
		}
		raw.States.Steps[name] = step
	}
}

func embeddedSchemaError(reference schema.Reference, cause error) error {
	return domainerrors.NewSystemError(
		domainerrors.ErrorCodeSystemIOReadFailed, "load embedded schema "+reference.String(),
		map[string]any{"schema": reference.String()}, cause,
	)
}

func cloneSchemaArtifact(artifact *schema.Artifact) schema.Artifact {
	owned := *artifact
	owned.Content = slices.Clone(artifact.Content)
	return owned
}
