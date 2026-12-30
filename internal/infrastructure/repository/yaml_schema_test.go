package repository_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/application"
	domainerrors "github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/awf-project/cli/internal/infrastructure/analyzer"
	. "github.com/awf-project/cli/internal/infrastructure/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	_ ports.SchemaCatalogue           = (*EmbeddedSchemaCatalogue)(nil)
	_ ports.WorkflowSchemaInterpreter = (*YAMLWorkflowSchemaInterpreter)(nil)
)

func TestWorkflowSchemaCatalog(t *testing.T) {
	ctx := context.Background()
	before := readSchemaArtifactFiles(t)

	//nolint:misspell // The exact frozen subtest name uses the domain term catalogue.
	t.Run("catalogue_results_are_complete_ordered_and_defensively_owned", func(t *testing.T) {
		catalog, err := NewEmbeddedSchemaCatalogue("0.14.0")
		require.NoError(t, err)
		require.NotNil(t, catalog)

		artifacts, err := catalog.ListSchemas(ctx)
		require.NoError(t, err)
		require.Len(t, artifacts, 3)
		assert.Equal(t, []string{"1.0.0", "1.1.0", "1.2.0"}, artifactVersions(artifacts))

		epochs := schema.NewCompatibilityPolicy().Epochs()
		require.Len(t, epochs, len(artifacts))
		for i := range artifacts {
			artifact := artifacts[i]
			assert.Equal(t, schema.WorkflowSchemaID, artifact.Reference.ID)
			assert.Equal(t, epochs[i].Schema, artifact.Reference)
			assert.Equal(t, epochs[i].MaxCLI.String(), artifact.CLIVersion)
			assert.NotEmpty(t, artifact.Digest)
			require.NoError(t, artifact.VerifyDigest())
			assertCanonicalSchemaShape(t, artifact.Content)
		}

		original := slices.Clone(artifacts[0].Content)
		artifacts[0].Content[0] ^= 0xff
		again, err := catalog.ListSchemas(ctx)
		require.NoError(t, err)
		assert.Equal(t, original, again[0].Content)
	})

	//nolint:misspell // The exact frozen subtest name uses the domain term catalogue.
	t.Run("returns_unsupported_version_for_unknown_catalogue_lookup", func(t *testing.T) {
		catalog, err := NewEmbeddedSchemaCatalogue("0.14.0")
		require.NoError(t, err)
		unknown := mustSchemaReference(t, "9.0.0")

		_, err = catalog.GetSchema(ctx, unknown)
		require.Error(t, err)
		var unsupported *schema.UnsupportedVersionError
		require.ErrorAs(t, err, &unsupported)
		assert.Equal(t, unknown, unsupported.Reference)
		assert.Equal(t, []string{"1.0.0", "1.1.0", "1.2.0"}, referenceVersions(unsupported.Supported))
		assert.Equal(t, "schema awf.workflow@9.0.0 is not supported locally", unsupported.Error())
		structured := assertStructuredError(
			t, err, domainerrors.ErrorCodeUserSchemaUnsupportedVersion, unsupported.Error(),
		)
		assert.Same(t, unsupported, structured.Cause)
		assert.ErrorIs(t, err, unsupported)
	})

	const (
		malformedSchema = `{"fields":`
		validSchema     = `{"fields":[],"operations":[],"examples":[]}`
	)
	for _, tc := range []struct {
		name    string
		content string
		digest  string
	}{
		{
			name:    "rejects_malformed_embedded_content",
			content: malformedSchema,
			digest:  sha256Hex([]byte(malformedSchema)),
		},
		{
			name:    "rejects_embedded_digest_mismatch",
			content: validSchema + " ",
			digest:  sha256Hex([]byte(validSchema)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			artifact := schema.Artifact{
				Reference:  mustSchemaReference(t, "1.2.0"),
				CLIVersion: "0.14.0",
				Content:    []byte(tc.content),
				Digest:     tc.digest,
			}
			decoded, diagnostics, err := NewYAMLWorkflowSchemaInterpreter().ValidateAndDecodeWorkflow(
				ctx, artifact, "must-not-be-read.yaml", []byte(validTerminalWorkflow),
			)
			require.Error(t, err)
			assert.Nil(t, decoded)
			assert.Empty(t, diagnostics)
			assertStructuredError(t, err, domainerrors.ErrorCodeSystemIOReadFailed, "load embedded schema awf.workflow@1.2.0")
		})
	}

	t.Run("latest_schema_is_generated_without_a_snapshot", func(t *testing.T) {
		current, _, err := GenerateCurrentWorkflowSchema()
		require.NoError(t, err)
		require.NotContains(t, before, "awf.workflow-"+current.Reference.Version.String()+".json")
		catalog, err := NewEmbeddedSchemaCatalogue("0.14.0")
		require.NoError(t, err)
		actual, err := catalog.GetSchema(ctx, current.Reference)
		require.NoError(t, err)
		require.Equal(t, current, actual)
	})

	t.Run("matches_immutable_golden_digests", func(t *testing.T) {
		golden := map[string]string{
			"awf.workflow-1.0.0.json": "f790f0c046a693819e73e2b496b371287cfe764702617fda812b32eb5fb2bf10",
			"awf.workflow-1.1.0.json": "7fe60b5b5ce28da3de46924aada8a177180bd7bee8de0ae79139afc4878b7c46",
		}
		require.Len(t, before, len(golden))
		for name, content := range before {
			assert.Equal(t, golden[name], sha256Hex(content), name)
		}
	})

	t.Run("catalog_and_generation_emit_no_confidential_output", func(t *testing.T) {
		var output bytes.Buffer
		previousWriter := log.Writer()
		previousFlags := log.Flags()
		previousPrefix := log.Prefix()
		log.SetOutput(&output)
		log.SetFlags(0)
		log.SetPrefix("")
		t.Cleanup(func() {
			log.SetOutput(previousWriter)
			log.SetFlags(previousFlags)
			log.SetPrefix(previousPrefix)
		})

		catalog, err := NewEmbeddedSchemaCatalogue("0.14.0")
		require.NoError(t, err)
		_, err = catalog.ListSchemas(ctx)
		require.NoError(t, err)
		_, _, err = GenerateCurrentWorkflowSchema()
		require.NoError(t, err)
		assert.Empty(t, output.String())
	})

	t.Run("generation_is_canonical_deterministic_and_matches_shared_validation", func(t *testing.T) {
		first, firstExamples, err := GenerateCurrentWorkflowSchema()
		require.NoError(t, err)
		second, secondExamples, err := GenerateCurrentWorkflowSchema()
		require.NoError(t, err)

		assert.Equal(t, mustSchemaReference(t, "1.2.0"), first.Reference)
		assert.Equal(t, "0.14.0", first.CLIVersion)
		assert.Equal(t, first, second)
		assert.Equal(t, firstExamples, secondExamples)
		require.NoError(t, first.VerifyDigest())
		require.NotEmpty(t, firstExamples)
		assert.True(t, sort.SliceIsSorted(firstExamples, func(i, j int) bool {
			return firstExamples[i].Name < firstExamples[j].Name
		}))
		var generatedDocument struct {
			Examples []map[string]any `json:"examples"`
		}
		require.NoError(t, json.Unmarshal(first.Content, &generatedDocument))
		expectedValidity := map[string]bool{"valid-all-execution-forms": true, "invalid-undefined-input": false}
		for _, example := range firstExamples {
			if valid, ok := expectedValidity[example.Name]; ok {
				assert.Equal(t, valid, example.ExpectedValid, example.Name)
				delete(expectedValidity, example.Name)
			}
		}
		assert.Empty(t, expectedValidity)
		assertGeneratedInventoryExample(t, generatedDocument.Examples)
		assertGeneratedExamples(t, first, firstExamples)
	})

	t.Run("validates_and_decodes_each_historical_artifact", func(t *testing.T) {
		catalog, err := NewEmbeddedSchemaCatalogue("0.14.0")
		require.NoError(t, err)
		interpreter := NewYAMLWorkflowSchemaInterpreter()
		require.NotNil(t, interpreter)

		for _, version := range []string{"1.0.0", "1.1.0", "1.2.0"} {
			t.Run(version, func(t *testing.T) {
				artifact, getErr := catalog.GetSchema(ctx, mustSchemaReference(t, version))
				require.NoError(t, getErr)
				source := []byte(validTerminalWorkflow)
				original := slices.Clone(source)

				first, diagnostics, decodeErr := interpreter.ValidateAndDecodeWorkflow(
					ctx, artifact, "virtual/does-not-exist.yaml", source,
				)
				require.NoError(t, decodeErr)
				assert.Empty(t, diagnostics)
				require.NotNil(t, first)
				assert.Equal(t, original, source)
				assert.Equal(t, "workflow-owned-version", first.Version)
				assert.Equal(t, mustSchemaReference(t, "9.9.9"), *first.Schema)
				require.NoError(t, validateGeneratedWorkflow(first, "historical-"+version))
				source[0] = 'X'
				assert.Equal(t, "schema-terminal", first.Name, "decoded aggregate must not retain caller bytes")

				second, _, decodeErr := interpreter.ValidateAndDecodeWorkflow(
					ctx, artifact, "virtual/does-not-exist.yaml", original,
				)
				require.NoError(t, decodeErr)
				require.NotSame(t, first, second)
				first.Name = "caller-mutated"
				assert.Equal(t, "schema-terminal", second.Name)
			})
		}

		assertHistoricalTimeoutDefaults(t, catalog, interpreter)
		assertHistoricalFieldBoundaries(t, catalog, interpreter)
	})

	t.Run("rejects_source_that_violates_selected_artifact", func(t *testing.T) {
		catalog, err := NewEmbeddedSchemaCatalogue("0.14.0")
		require.NoError(t, err)
		artifact, err := catalog.GetSchema(ctx, mustSchemaReference(t, "1.1.0"))
		require.NoError(t, err)
		source := []byte(workflowWithCurrentRequiresAndLegacyFields)
		original := slices.Clone(source)

		decoded, diagnostics, err := NewYAMLWorkflowSchemaInterpreter().ValidateAndDecodeWorkflow(
			ctx, artifact, "not-on-disk.yaml", source,
		)
		require.NoError(t, err)
		assert.Nil(t, decoded)
		require.NotEmpty(t, diagnostics)
		assert.Equal(t, original, source)
		require.GreaterOrEqual(t, len(diagnostics), 3, "sorting must cover multiple independent violations")
		assertSortedDiagnostics(t, diagnostics)
		assertDiagnostic(t, diagnostics, "requires", "schema_field_unavailable")
		assertDiagnostic(t, diagnostics, "states.*.initial_prompt", "schema_field_unavailable")
		assertDiagnostic(t, diagnostics, "states.*.conversation.max_turns", "schema_field_unavailable")

		for _, version := range []string{"1.0.0", "1.1.0", "1.2.0"} {
			t.Run("rejects_unknown_top_level_field_"+version, func(t *testing.T) {
				artifact, getErr := catalog.GetSchema(ctx, mustSchemaReference(t, version))
				require.NoError(t, getErr)
				unknownTopLevel := []byte(validTerminalWorkflow + "future_setting: enabled\n")

				decoded, diagnostics, decodeErr := NewYAMLWorkflowSchemaInterpreter().ValidateAndDecodeWorkflow(
					ctx, artifact, "unknown-top-level.yaml", unknownTopLevel,
				)
				require.NoError(t, decodeErr)
				assert.Nil(t, decoded)
				assert.Equal(t, []schema.Diagnostic{{
					Path:     "future_setting",
					Severity: schema.SeverityError,
					Code:     "schema_field_unavailable",
					Message:  "field is unavailable in the selected schema",
				}}, diagnostics)
			})
		}
	})

	t.Run("historical_artifacts_reject_fields_absent_from_terminal_sources", func(t *testing.T) {
		catalog, err := NewEmbeddedSchemaCatalogue("0.14.0")
		require.NoError(t, err)
		interpreter := NewYAMLWorkflowSchemaInterpreter()
		for version, paths := range map[string][]string{
			"1.0.0": {"states.*.conversation.session", "states.*.mcp_proxy", "states.*.role", "states.*.skills"},
			"1.1.0": {"states.*.conversation.session"},
		} {
			t.Run(version, func(t *testing.T) {
				artifact, getErr := catalog.GetSchema(ctx, mustSchemaReference(t, version))
				require.NoError(t, getErr)
				decoded, diagnostics, decodeErr := interpreter.ValidateAndDecodeWorkflow(
					ctx, artifact, "historical-inventory.yaml", []byte(workflowWithPostHistoricalFields),
				)
				require.NoError(t, decodeErr)
				assert.Nil(t, decoded)
				for _, path := range paths {
					assertDiagnostic(t, diagnostics, path, "schema_field_unavailable")
				}
			})
		}
	})

	t.Run("rejects_values_outside_authoritative_validator_metadata", func(t *testing.T) {
		catalog, err := NewEmbeddedSchemaCatalogue("0.14.0")
		require.NoError(t, err)
		for _, version := range []string{"1.0.0", "1.1.0", "1.2.0"} {
			artifact, getErr := catalog.GetSchema(ctx, mustSchemaReference(t, version))
			require.NoError(t, getErr)
			decoded, diagnostics, decodeErr := NewYAMLWorkflowSchemaInterpreter().ValidateAndDecodeWorkflow(
				ctx, artifact, "invalid-status.yaml", []byte(invalidTerminalStatusWorkflow),
			)
			require.NoError(t, decodeErr)
			assert.Nil(t, decoded)
			assertDiagnostic(t, diagnostics, "states.*.status", "schema_enum")
		}
	})

	t.Run("preserves_interpreter_diagnostics_without_shared_validation", func(t *testing.T) {
		catalog, err := NewEmbeddedSchemaCatalogue("0.14.0")
		require.NoError(t, err)
		artifact, err := catalog.GetSchema(ctx, mustSchemaReference(t, "1.2.0"))
		require.NoError(t, err)

		decoded, diagnostics, err := NewYAMLWorkflowSchemaInterpreter().ValidateAndDecodeWorkflow(
			ctx, artifact, "not-on-disk.yaml", []byte(invalidDomainWorkflow),
		)
		require.NoError(t, err)
		assert.Empty(t, diagnostics)
		require.NotNil(t, decoded)
		require.Error(t, validateGeneratedWorkflow(decoded, "invalid-domain"))
	})

	for _, tc := range []struct {
		name   string
		source string
	}{
		{name: "preserves_source_parse_errors_without_reading_path", source: "name: [unterminated"},
		{name: "preserves_source_mapping_errors_without_reading_path", source: "name: mapped\nstates: []\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog, err := NewEmbeddedSchemaCatalogue("0.14.0")
			require.NoError(t, err)
			artifact, err := catalog.GetSchema(ctx, mustSchemaReference(t, "1.2.0"))
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "does-not-exist.yaml")

			decoded, diagnostics, err := NewYAMLWorkflowSchemaInterpreter().ValidateAndDecodeWorkflow(
				ctx, artifact, path, []byte(tc.source),
			)
			require.Error(t, err)
			assert.Nil(t, decoded)
			assert.Empty(t, diagnostics)
			var structured *domainerrors.StructuredError
			require.ErrorAs(t, err, &structured)
			assert.Equal(t, domainerrors.ErrorCodeWorkflowParseYAMLSyntax, structured.Code)
			assert.Equal(t, path, structured.Details["file"])
			require.Error(t, structured.Cause)
			assert.ErrorIs(t, err, structured.Cause)
		})
	}

	assert.Equal(t, before, readSchemaArtifactFiles(t))
}

const validTerminalWorkflow = `name: schema-terminal
version: workflow-owned-version
schema:
  id: awf.workflow
  version: 9.9.9
states:
  initial: done
  done:
    type: terminal
    status: success
`

const workflowWithCurrentRequires = `name: current-requires
requires:
  plugins:
    synthetic-plugin: ">=1.0.0"
states:
  initial: done
  done:
    type: terminal
    status: success
`

const workflowWithCurrentRequiresAndLegacyFields = `name: current-requires
requires:
  plugins:
    synthetic-plugin: ">=1.0.0"
states:
  initial: ask
  ask:
    type: agent
    provider: codex
    initial_prompt: synthetic prompt
    conversation:
      max_turns: 3
    on_success: done
  done:
    type: terminal
    status: success
`

const invalidDomainWorkflow = `name: invalid-domain
states:
  initial: missing
  done:
    type: terminal
    status: success
`

const workflowWithPostHistoricalFields = `name: post-historical-fields
states:
  initial: ask
  ask:
    type: agent
    provider: codex
    prompt: synthetic prompt
    role: synthetic-role
    skills: [synthetic-skill]
    conversation:
      session: synthetic-session
    mcp_proxy:
      enable: true
      intercept_builtins: true
    on_success: done
  done:
    type: terminal
    status: success
`

const invalidTerminalStatusWorkflow = `name: invalid-terminal-status
states:
  initial: done
  done:
    type: terminal
    status: maybe
`

type acceptingExpressionValidator struct{}

func (acceptingExpressionValidator) Compile(string) error { return nil }

func assertHistoricalTimeoutDefaults(
	t *testing.T,
	catalog *EmbeddedSchemaCatalogue,
	interpreter *YAMLWorkflowSchemaInterpreter,
) {
	t.Helper()
	const source = `name: timeout-boundaries
states:
  initial: agent_omitted
  agent_omitted:
    type: agent
    provider: codex
    prompt: synthetic prompt
    on_success: agent_zero
  agent_zero:
    type: agent
    provider: codex
    prompt: synthetic prompt
    timeout: 0
    on_success: child_positive
  child_positive:
    type: call_workflow
    workflow: child
    timeout: 45
    on_success: child_omitted
  child_omitted:
    type: call_workflow
    workflow: child
    on_success: done
  done:
    type: terminal
    status: success
`

	for _, version := range []string{"1.0.0", "1.1.0", "1.2.0"} {
		artifact, err := catalog.GetSchema(context.Background(), mustSchemaReference(t, version))
		require.NoError(t, err)
		decoded, diagnostics, err := interpreter.ValidateAndDecodeWorkflow(
			context.Background(), artifact, "timeouts.yaml", []byte(source),
		)
		require.NoError(t, err)
		assert.Empty(t, diagnostics)
		require.NotNil(t, decoded)
		require.NotNil(t, decoded.Steps["agent_omitted"].Agent)
		wantOmitted := 0
		if version == "1.0.0" || version == "1.1.0" {
			wantOmitted = 300
		}
		assert.Equal(t, wantOmitted, decoded.Steps["agent_omitted"].Agent.Timeout)
		assert.Zero(t, decoded.Steps["agent_zero"].Agent.Timeout)
		assert.Equal(t, 45, decoded.Steps["child_positive"].Timeout)
		assert.Equal(t, wantOmitted, decoded.Steps["child_omitted"].Timeout)
	}

	// A subsequent epoch must not turn a schema without a timeout default
	// into one that silently imposes the legacy five-minute timeout.
	current, _, err := GenerateCurrentWorkflowSchema()
	require.NoError(t, err)
	future, err := schema.NewArtifact(mustSchemaReference(t, "1.3.0"), "0.15.0", current.Content)
	require.NoError(t, err)
	decoded, diagnostics, err := interpreter.ValidateAndDecodeWorkflow(context.Background(), future, "timeouts.yaml", []byte(source))
	require.NoError(t, err)
	require.Empty(t, diagnostics)
	require.Zero(t, decoded.Steps["agent_omitted"].Agent.Timeout)
	require.Zero(t, decoded.Steps["child_omitted"].Timeout)
}

func assertHistoricalFieldBoundaries(
	t *testing.T,
	catalog *EmbeddedSchemaCatalogue,
	interpreter *YAMLWorkflowSchemaInterpreter,
) {
	t.Helper()
	const legacy = `name: legacy-conversation
states:
  initial: ask
  ask:
    type: agent
    provider: codex
    initial_prompt: synthetic prompt
    conversation:
      max_turns: 3
      max_context_tokens: 4096
      strategy: sliding_window
      stop_condition: complete
      inject_context: synthetic context
    on_success: done
  done:
    type: terminal
    status: success
`
	const legacyWithEqualPrompts = `name: legacy-prompts
states:
  initial: ask
  ask:
    type: agent
    provider: codex
    prompt: synthetic prompt
    initial_prompt: synthetic prompt
    on_success: done
  done:
    type: terminal
    status: success
`
	const legacyWithConflictingPrompts = `name: legacy-prompt-conflict
states:
  initial: ask
  ask:
    type: agent
    provider: codex
    prompt: current prompt
    initial_prompt: historical prompt
    on_success: done
  done:
    type: terminal
    status: success
`

	for _, version := range []string{"1.0.0", "1.1.0", "1.2.0"} {
		artifact, err := catalog.GetSchema(context.Background(), mustSchemaReference(t, version))
		require.NoError(t, err)
		decoded, diagnostics, err := interpreter.ValidateAndDecodeWorkflow(
			context.Background(), artifact, "legacy.yaml", []byte(legacy),
		)
		require.NoError(t, err)
		if version == "1.0.0" {
			require.NotNil(t, decoded)
			assert.Empty(t, diagnostics)
			require.NoError(t, validateGeneratedWorkflow(decoded, "legacy-conversation"))
			for _, source := range []string{legacyWithEqualPrompts, legacyWithConflictingPrompts} {
				decoded, diagnostics, err = interpreter.ValidateAndDecodeWorkflow(
					context.Background(), artifact, "legacy-prompts.yaml", []byte(source),
				)
				require.NoError(t, err)
				assert.Empty(t, diagnostics)
				require.NotNil(t, decoded)
			}
			decoded, diagnostics, err = interpreter.ValidateAndDecodeWorkflow(
				context.Background(), artifact, "requires.yaml", []byte(workflowWithCurrentRequires),
			)
			require.NoError(t, err)
			assert.Nil(t, decoded)
			assertDiagnostic(t, diagnostics, "requires", "schema_field_unavailable")
			continue
		}
		assert.Nil(t, decoded)
		assertDiagnostic(t, diagnostics, "states.*.initial_prompt", "schema_field_unavailable")
		for _, field := range []string{"max_turns", "max_context_tokens", "strategy", "stop_condition", "inject_context"} {
			assertDiagnostic(t, diagnostics, "states.*.conversation."+field, "schema_field_unavailable")
		}
		if version == "1.2.0" {
			decoded, diagnostics, err = interpreter.ValidateAndDecodeWorkflow(
				context.Background(), artifact, "requires.yaml", []byte(workflowWithCurrentRequires),
			)
			require.NoError(t, err)
			assert.Empty(t, diagnostics)
			require.NotNil(t, decoded)
		}
	}
}

func assertGeneratedExamples(t *testing.T, artifact schema.Artifact, examples []GeneratedExample) {
	t.Helper()
	interpreter := NewYAMLWorkflowSchemaInterpreter()
	require.NotNil(t, interpreter)
	validCount := 0
	invalidCount := 0
	for i := range examples {
		example := examples[i]
		t.Run("example_"+example.Name, func(t *testing.T) {
			require.NotEmpty(t, example.Name)
			require.NotEmpty(t, example.WorkflowYAML)
			for _, sentinel := range []string{"workflow-secret", "plugin-token", "PASSWORD=", "API_KEY="} {
				assert.NotContains(t, string(example.WorkflowYAML), sentinel)
			}

			decoded, diagnostics, err := interpreter.ValidateAndDecodeWorkflow(
				context.Background(), artifact, example.Name+".yaml", example.WorkflowYAML,
			)
			require.NoError(t, err)
			if example.ExpectedValid {
				validCount++
				assert.Empty(t, diagnostics)
				require.NotNil(t, decoded)
				require.NoError(t, validateGeneratedWorkflow(decoded, example.Name))
				return
			}

			invalidCount++
			require.Nil(t, decoded)
			require.NotEmpty(t, diagnostics)
			assertSortedDiagnostics(t, diagnostics)
			assertGeneratedInvalidExampleDiagnostics(t, example.Name, diagnostics)
			assertNoConfidentialSentinels(t, diagnostics, nil)

			mapped := loadGeneratedExampleWithCanonicalRepository(t, example)
			sharedErr := validateGeneratedWorkflow(mapped, example.Name)
			require.Error(t, sharedErr)
			assertGeneratedInvalidExampleSharedValidation(t, example.Name, sharedErr)
			assertNoConfidentialSentinels(t, nil, sharedErr)
		})
	}
	assert.Positive(t, validCount)
	assert.Positive(t, invalidCount)
}

// assertGeneratedInvalidExampleDiagnostics deliberately checks the interpreter's
// public diagnostic contract rather than re-reading expected diagnostics from
// the generated artifact. The generator's fixtures name their invalid condition
// and must expose a concrete path and code for it.
func assertGeneratedInvalidExampleDiagnostics(t *testing.T, name string, diagnostics []schema.Diagnostic) {
	t.Helper()
	expected := map[string]schema.Diagnostic{
		"invalid-undefined-input": {
			Path: "states.*.prompt", Severity: schema.SeverityError, Code: "schema_undefined_input",
			Message: "template references an undefined input",
		},
	}
	require.Contains(t, expected, name)
	assert.Equal(t, []schema.Diagnostic{expected[name]}, diagnostics)
}

func assertGeneratedInvalidExampleSharedValidation(t *testing.T, name string, err error) {
	t.Helper()
	validationErrors := collectValidationErrors(err)
	require.NotEmpty(t, validationErrors, "example %q must expose a shared-validation path and code", name)
	expected := map[string]workflow.ValidationError{
		"invalid-undefined-input": {
			Level: workflow.ValidationLevelError, Code: workflow.ErrUndefinedInput,
			Path: "steps.ask.agent.prompt", Message: `undefined input "missing" referenced in prompt`,
		},
	}
	require.Contains(t, expected, name)
	assert.Equal(t, []workflow.ValidationError{expected[name]}, validationErrors)
}

func collectValidationErrors(err error) []workflow.ValidationError {
	if err == nil {
		return nil
	}
	var validation workflow.ValidationError
	if errors.As(err, &validation) {
		return []workflow.ValidationError{validation}
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var result []workflow.ValidationError
		for _, child := range joined.Unwrap() {
			result = slices.Concat(result, collectValidationErrors(child))
		}
		return result
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return collectValidationErrors(wrapped.Unwrap())
	}
	return nil
}

func assertNoConfidentialSentinels(t *testing.T, diagnostics []schema.Diagnostic, err error) {
	t.Helper()
	output := ""
	for i := range diagnostics {
		output += diagnostics[i].Path + diagnostics[i].Message + string(diagnostics[i].Code)
	}
	if err != nil {
		output += err.Error()
	}
	for _, sentinel := range []string{"workflow-secret", "plugin-token", "PASSWORD=", "API_KEY="} {
		assert.NotContains(t, output, sentinel)
	}
}

func loadGeneratedExampleWithCanonicalRepository(
	t *testing.T,
	example GeneratedExample,
) *workflow.Workflow {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "example.yaml"), example.WorkflowYAML, 0o600))
	decoded, err := NewYAMLRepository(dir).Load(context.Background(), "example")
	require.NoError(t, err)
	return decoded
}

func validateGeneratedWorkflow(wf *workflow.Workflow, name string) error {
	service := application.NewWorkflowService(nil, nil, nil, nil, acceptingExpressionValidator{})
	service.SetTemplateAnalyzer(analyzer.NewInterpolationAnalyzer())
	return service.ValidateLoadedWorkflow(context.Background(), wf, name, ports.ValidateOptions{SkipPlugins: true})
}

func assertCanonicalSchemaShape(t *testing.T, content []byte) {
	t.Helper()
	var document struct {
		Fields     []map[string]any `json:"fields"`
		Operations []map[string]any `json:"operations"`
		Examples   []map[string]any `json:"examples"`
	}
	require.NoError(t, json.Unmarshal(content, &document))
	require.NotEmpty(t, document.Fields)
	require.NotEmpty(t, document.Operations)
	require.NotEmpty(t, document.Examples)

	fieldPaths := descriptorStrings(document.Fields, "path")
	operationNames := descriptorStrings(document.Operations, "name")
	exampleNames := descriptorStrings(document.Examples, "name")
	assert.True(t, sort.StringsAreSorted(fieldPaths))
	assert.True(t, sort.StringsAreSorted(operationNames))
	assert.True(t, sort.StringsAreSorted(exampleNames))
	for _, path := range []string{
		"states.*.command", "states.*.operation", "states.*.parallel", "states.*.items",
		"states.*.while", "states.*.workflow", "states.*.provider", "states.*.on_failure",
	} {
		assert.Contains(t, fieldPaths, path)
	}
	if hasCurrentRequiresDescriptor(document.Fields) {
		for _, tag := range authoritativeYAMLTags(t) {
			assert.True(t, hasDescriptorSuffix(fieldPaths, tag), "missing descriptor for authoritative YAML tag %q", tag)
		}
	}
	for i := range document.Fields {
		for _, key := range []string{
			"path", "type", "required", "description", "constraints", "enum",
			"excludes", "examples", "deprecated",
		} {
			assert.Contains(t, document.Fields[i], key)
		}
	}
	for i := range document.Operations {
		for _, key := range []string{"name", "description", "inputs", "outputs"} {
			assert.Contains(t, document.Operations[i], key)
		}
	}
}

func hasCurrentRequiresDescriptor(fields []map[string]any) bool {
	for i := range fields {
		if fields[i]["path"] != "requires" {
			continue
		}
		excludes, _ := fields[i]["excludes"].([]any)
		for _, excluded := range excludes {
			if excluded == "unavailable" {
				return false
			}
		}
		return true
	}
	return false
}

func assertGeneratedInventoryExample(t *testing.T, examples []map[string]any) {
	t.Helper()
	for i := range examples {
		if examples[i]["name"] != "valid-all-execution-forms" {
			continue
		}
		yamlText, ok := examples[i]["workflow_yaml"].(string)
		require.True(t, ok)
		for _, executionForm := range []string{
			"type: step", "type: agent", "type: parallel", "type: operation",
			"type: call_workflow", "type: for_each", "type: while", "type: terminal",
			"on_success:", "on_failure:",
		} {
			assert.Contains(t, yamlText, executionForm)
		}
		return
	}
	assert.Fail(t, "generated execution inventory example not found")
}

// authoritativeYAMLTags reads the parser DTO instead of the generated JSON,
// ensuring a self-consistent generator cannot omit a known parser field.
func authoritativeYAMLTags(t *testing.T) []string {
	t.Helper()
	content, err := os.ReadFile("yaml_types.go")
	require.NoError(t, err)
	matches := regexp.MustCompile(`yaml:"([^,"]+)`).FindAllStringSubmatch(string(content), -1)
	tags := make([]string, 0, len(matches))
	seen := make(map[string]struct{}, len(matches))
	for _, match := range matches {
		tag := match[1]
		if tag == "-" {
			continue
		}
		if _, duplicate := seen[tag]; duplicate {
			continue
		}
		seen[tag] = struct{}{}
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	return tags
}

func hasDescriptorSuffix(paths []string, tag string) bool {
	for _, path := range paths {
		if path == tag || strings.HasSuffix(path, "."+tag) {
			return true
		}
	}
	return false
}

func descriptorStrings(descriptors []map[string]any, key string) []string {
	values := make([]string, len(descriptors))
	for i := range descriptors {
		values[i], _ = descriptors[i][key].(string)
	}
	return values
}

func assertStructuredError(
	t *testing.T,
	err error,
	wantCode domainerrors.ErrorCode,
	wantMessage string,
) *domainerrors.StructuredError {
	t.Helper()
	var structured *domainerrors.StructuredError
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, wantCode, structured.Code)
	assert.Equal(t, wantMessage, structured.Message)
	require.Error(t, structured.Cause)
	assert.ErrorIs(t, err, structured.Cause)
	return structured
}

func assertDiagnostic(t *testing.T, diagnostics []schema.Diagnostic, path, code string) {
	t.Helper()
	for i := range diagnostics {
		if diagnostics[i].Path == path && diagnostics[i].Code == schema.DiagnosticCode(code) {
			assert.Equal(t, schema.SeverityError, diagnostics[i].Severity)
			return
		}
	}
	assert.Fail(t, "diagnostic not found", "path=%q code=%q diagnostics=%v", path, code, diagnostics)
}

func assertSortedDiagnostics(t *testing.T, diagnostics []schema.Diagnostic) {
	t.Helper()
	assert.True(t, sort.SliceIsSorted(diagnostics, func(i, j int) bool {
		if diagnostics[i].Path != diagnostics[j].Path {
			return diagnostics[i].Path < diagnostics[j].Path
		}
		return diagnostics[i].Code < diagnostics[j].Code
	}))
}

func mustSchemaReference(t *testing.T, version string) schema.Reference {
	t.Helper()
	reference, err := schema.ParseReference(schema.WorkflowSchemaID, version)
	require.NoError(t, err)
	return reference
}

func artifactVersions(artifacts []schema.Artifact) []string {
	versions := make([]string, len(artifacts))
	for i := range artifacts {
		versions[i] = artifacts[i].Reference.Version.String()
	}
	return versions
}

func referenceVersions(references []schema.Reference) []string {
	versions := make([]string, len(references))
	for i := range references {
		versions[i] = references[i].Version.String()
	}
	return versions
}

func readSchemaArtifactFiles(t *testing.T) map[string][]byte {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join("schema_artifacts", "awf.workflow-*.json"))
	require.NoError(t, err)
	require.Len(t, matches, len(schema.NewCompatibilityPolicy().Epochs())-1)
	result := make(map[string][]byte, len(matches))
	for _, path := range matches {
		content, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		result[filepath.Base(path)] = content
	}
	return result
}

func sha256Hex(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
