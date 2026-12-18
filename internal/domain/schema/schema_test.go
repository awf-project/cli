package schema_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/pkg/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchemaVersionResolutionReportsAmbiguousAndFutureWorkflows(t *testing.T) {
	v100 := mustReference(t, "1.0.0")
	v110 := mustReference(t, "1.1.0")
	v120 := mustReference(t, "1.2.0")
	artifacts := []schema.Artifact{
		mustArtifact(t, v120, []byte(`{"version":"1.2.0"}`)),
		mustArtifact(t, v100, []byte(`{"version":"1.0.0"}`)),
		mustArtifact(t, v110, []byte(`{"version":"1.1.0"}`)),
	}
	resolver, err := schema.NewResolver(artifacts)
	require.NoError(t, err)

	t.Run("resolves an exact schema without aliasing artifact bytes", func(t *testing.T) {
		got, resolveErr := resolver.ResolveExact(v110)
		require.NoError(t, resolveErr)
		assert.Equal(t, v110, got.Reference)
		require.Equal(t, []byte(`{"version":"1.1.0"}`), got.Content)

		got.Content[0] = 'x'
		again, resolveErr := resolver.ResolveExact(v110)
		require.NoError(t, resolveErr)
		assert.Equal(t, []byte(`{"version":"1.1.0"}`), again.Content)
	})

	t.Run("infers the only schema with no validation errors", func(t *testing.T) {
		resolution, inferErr := resolver.Infer(func(artifact schema.Artifact) []schema.Diagnostic {
			if artifact.Reference == v110 {
				return nil
			}
			return []schema.Diagnostic{{
				Path:     "steps[0].operation",
				Severity: schema.SeverityError,
				Code:     schema.DiagnosticCode("schema_validation_failed"),
				Message:  "operation is unavailable in this schema",
			}}
		})

		require.NoError(t, inferErr)
		assert.Equal(t, v110, resolution.Reference)
		assert.True(t, resolution.Inferred)
		assert.Equal(t, []schema.Reference{v110}, resolution.Candidates)
	})

	t.Run("reports every viable candidate in semantic version order", func(t *testing.T) {
		_, inferErr := resolver.Infer(func(artifact schema.Artifact) []schema.Diagnostic {
			if artifact.Reference == v120 {
				return []schema.Diagnostic{{
					Path:     "steps[0].operation",
					Severity: schema.SeverityError,
					Code:     schema.DiagnosticCode("schema_validation_failed"),
					Message:  "operation is unavailable in this schema",
				}}
			}
			return nil
		})

		var ambiguous *schema.AmbiguousVersionError
		require.ErrorAs(t, inferErr, &ambiguous)
		assert.Equal(t, []schema.Reference{v100, v110}, ambiguous.Candidates)
		assert.Equal(t, "workflow matches multiple schema versions: 1.0.0, 1.1.0", ambiguous.Error())
		require.NotEmpty(t, ambiguous.Diagnostics)
		assert.Equal(t, "schema", ambiguous.Diagnostics[0].Path)
		assert.Equal(t, schema.DiagnosticCode("schema_ambiguous_version"), ambiguous.Diagnostics[0].Code)
		assertDiagnosticIsSafe(t, ambiguous.Diagnostics[0], []string{"workflow-secret", "plugin-token"})
	})

	t.Run("rejects an unknown future version without falling back", func(t *testing.T) {
		future := mustReference(t, "9.0.0")
		_, resolveErr := resolver.ResolveExact(future)

		var unsupported *schema.UnsupportedVersionError
		require.ErrorAs(t, resolveErr, &unsupported)
		assert.Equal(t, future, unsupported.Reference)
		assert.Equal(t, []schema.Reference{v100, v110, v120}, unsupported.Supported)
		assert.Equal(t, "schema awf.workflow@9.0.0 is not supported locally", unsupported.Error())
		assertErrorDiagnostic(t, resolveErr, "schema.version", "schema_unsupported_version")
	})

	t.Run("rejects empty and malformed references", func(t *testing.T) {
		tests := []struct {
			name    string
			id      string
			version string
		}{
			{name: "empty id", version: "1.0.0"},
			{name: "empty version", id: schema.WorkflowSchemaID},
			{name: "malformed version", id: schema.WorkflowSchemaID, version: "tomorrow"},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, parseErr := schema.ParseReference(tt.id, tt.version)

				var invalid *schema.InvalidReferenceError
				require.ErrorAs(t, parseErr, &invalid)
				assert.Equal(t, tt.id, invalid.ID)
				assert.Equal(t, tt.version, invalid.Version)
				assert.NotEmpty(t, invalid.Reason)
				assert.Equal(t, "invalid schema reference: "+invalid.Reason, invalid.Error())

				wantPath := "schema.version"
				wantCode := schema.DiagnosticCode("schema_reference_malformed")
				if tt.id == "" {
					wantPath = "schema.id"
					wantCode = schema.DiagnosticCode("schema_reference_empty")
				} else if tt.version == "" {
					wantCode = schema.DiagnosticCode("schema_reference_empty")
				}
				assertErrorDiagnostic(t, parseErr, wantPath, wantCode)
			})
		}
	})
}

func TestSchemaArtifactCanonicalBytesAndDigestAreDeterministic(t *testing.T) {
	ref := mustReference(t, "1.2.0")
	canonical := []byte(`{"properties":{"steps":{"type":"array"},"name":{"type":"string"}},"$id":"awf.workflow"}`)
	wantContent := []byte(`{"$id":"awf.workflow","properties":{"name":{"type":"string"},"steps":{"type":"array"}}}`)
	wantSum := sha256.Sum256(wantContent)
	wantDigest := hex.EncodeToString(wantSum[:])

	first, err := schema.NewArtifact(ref, "2.0.0", canonical)
	require.NoError(t, err)
	second, err := schema.NewArtifact(
		ref,
		"2.0.0",
		[]byte("{\n  \"$id\": \"awf.workflow\", \"properties\": {\"name\": {\"type\": \"string\"}, \"steps\": {\"type\": \"array\"}}\n}"),
	)
	require.NoError(t, err)

	assert.Equal(t, wantContent, first.Content)
	assert.Equal(t, first.Content, second.Content)
	assert.Equal(t, wantDigest, first.Digest)
	assert.Equal(t, first.Digest, second.Digest)
	assert.NoError(t, first.VerifyDigest())
	canonical[0] = 'x'
	require.NotEmpty(t, first.Content)
	assert.Equal(t, byte('{'), first.Content[0])

	tampered := first
	tampered.Content = slices.Clone(first.Content)
	tampered.Content[0] = 'x'
	assert.Error(t, tampered.VerifyDigest())

	revision := schema.NewRevision(first.Content)
	parsed, err := schema.ParseRevision(string(revision))
	require.NoError(t, err)
	assert.Equal(t, revision, parsed)
	assert.Len(t, revision, 64)

	_, err = schema.ParseRevision("ABC")
	var invalidRevision *schema.InvalidRevisionError
	require.ErrorAs(t, err, &invalidRevision)
	assert.Equal(t, "invalid source revision: expected 64 lowercase hexadecimal characters", invalidRevision.Error())

	assertPublicContractCompiles(t, ref, revision)
}

func mustReference(t *testing.T, version string) schema.Reference {
	t.Helper()
	ref, err := schema.ParseReference(schema.WorkflowSchemaID, version)
	require.NoError(t, err)
	require.NoError(t, ref.Validate())
	assert.Equal(t, schema.WorkflowSchemaID+"@"+version, ref.String())
	return ref
}

func mustArtifact(t *testing.T, ref schema.Reference, content []byte) schema.Artifact {
	t.Helper()
	artifact, err := schema.NewArtifact(ref, "2.0.0", content)
	require.NoError(t, err)
	return artifact
}

func assertDiagnosticIsSafe(t *testing.T, diagnostic schema.Diagnostic, forbidden []string) {
	t.Helper()
	rendered := strings.Join([]string{
		diagnostic.Path,
		string(diagnostic.Severity),
		string(diagnostic.Code),
		diagnostic.Message,
		diagnostic.ManualAction,
	}, " ")
	for _, value := range forbidden {
		assert.NotContains(t, rendered, value)
	}
}

func assertErrorDiagnostic(t *testing.T, err error, path string, code schema.DiagnosticCode) {
	t.Helper()
	diagnostic, ok := schema.DiagnosticForError(err)
	require.True(t, ok)
	assert.Equal(t, path, diagnostic.Path)
	assert.Equal(t, schema.SeverityError, diagnostic.Severity)
	assert.Equal(t, code, diagnostic.Code)
	assert.NotEmpty(t, diagnostic.Message)
	assert.NotEmpty(t, diagnostic.ManualAction)
	assertDiagnosticIsSafe(t, diagnostic, []string{
		"workflow-secret",
		"migrated-secret",
		"plugin-token",
		"environment-secret",
	})
}

func assertPublicContractCompiles(t *testing.T, ref schema.Reference, revision schema.Revision) {
	t.Helper()

	view := mapDocumentView{}
	rawBytes := []byte("name: workflow-secret")
	draft := []byte("name: migrated-secret")
	raw := schema.NewRawWorkflow("workflow.yaml", rawBytes, revision, &ref, view)
	preview := schema.NewMigrationPreview(ref, ref, []schema.Reference{ref}, revision, draft, "", nil)
	pluginSchema := schema.PluginSchema{
		Provider:          "fixture",
		PluginVersion:     "1.0.0",
		MetadataAvailable: true,
		Operations:        []pluginmodel.OperationSchema{{Name: "fixture.run", PluginName: "fixture"}},
	}
	stale := error(&schema.StaleRevisionError{Expected: revision, Actual: schema.NewRevision([]byte("changed"))})

	assert.Equal(t, "workflow.yaml", raw.Path)
	assert.Equal(t, draft, preview.Draft)
	rawBytes[0] = 'x'
	draft[0] = 'x'
	assert.Equal(t, []byte("name: workflow-secret"), raw.Bytes)
	assert.Equal(t, []byte("name: migrated-secret"), preview.Draft)
	assert.Len(t, pluginSchema.Operations, 1)
	var staleRevision *schema.StaleRevisionError
	require.True(t, errors.As(stale, &staleRevision))
	assert.Equal(t, "source revision changed: expected "+string(staleRevision.Expected)+", got "+string(staleRevision.Actual), staleRevision.Error())
	assert.Equal(t, registry.Version{Major: 1, Minor: 2, Patch: 0}, ref.Version)
}
