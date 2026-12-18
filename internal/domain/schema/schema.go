package schema

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/pkg/registry"
)

const WorkflowSchemaID = "awf.workflow"

type Reference struct {
	ID      string
	Version registry.Version
}

func ParseReference(id, version string) (Reference, error) {
	if strings.TrimSpace(id) == "" {
		return Reference{}, &InvalidReferenceError{ID: id, Version: version, Reason: "schema ID is empty"}
	}
	if strings.TrimSpace(version) == "" {
		return Reference{}, &InvalidReferenceError{ID: id, Version: version, Reason: "schema version is empty"}
	}

	parsed, err := registry.ParseVersion(version)
	if err != nil {
		return Reference{}, &InvalidReferenceError{
			ID: id, Version: version, Reason: "schema version is not valid semantic version syntax",
		}
	}

	ref := Reference{ID: id, Version: parsed}
	if err := ref.Validate(); err != nil {
		return Reference{}, err
	}
	return ref, nil
}

func (r Reference) Validate() error {
	if strings.TrimSpace(r.ID) == "" {
		return &InvalidReferenceError{ID: r.ID, Version: r.Version.String(), Reason: "schema ID is empty"}
	}
	if _, err := registry.ParseVersion(r.Version.String()); err != nil {
		return &InvalidReferenceError{
			ID: r.ID, Version: r.Version.String(), Reason: "schema version is not valid semantic version syntax",
		}
	}
	return nil
}

func (r Reference) String() string {
	return r.ID + "@" + r.Version.String()
}

type Artifact struct {
	Reference  Reference
	Digest     string
	CLIVersion string
	Content    []byte
}

func NewArtifact(ref Reference, cliVersion string, canonical []byte) (Artifact, error) {
	if err := ref.Validate(); err != nil {
		return Artifact{}, err
	}

	content, err := canonicalJSON(canonical)
	if err != nil {
		return Artifact{}, err
	}
	return Artifact{
		Reference:  ref,
		Digest:     digest(content),
		CLIVersion: cliVersion,
		Content:    content,
	}, nil
}

//nolint:gocritic // The frozen public API requires Artifact.VerifyDigest to use a value receiver.
func (a Artifact) VerifyDigest() error {
	if err := a.Reference.Validate(); err != nil {
		return err
	}
	if a.Digest != digest(a.Content) {
		return errors.New("schema artifact digest does not match content")
	}
	return nil
}

type Revision string

func NewRevision(source []byte) Revision {
	return Revision(digest(source))
}

func ParseRevision(value string) (Revision, error) {
	var invalid Revision
	if len(value) != sha256.Size*2 {
		return invalid, &InvalidRevisionError{Value: value}
	}
	decoded, err := hex.DecodeString(value)
	if err != nil || hex.EncodeToString(decoded) != value {
		return invalid, &InvalidRevisionError{Value: value}
	}
	return Revision(value), nil
}

type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

type DiagnosticCode string

type Diagnostic struct {
	Path         string
	Severity     Severity
	Code         DiagnosticCode
	Message      string
	ManualAction string
}

type RawWorkflow struct {
	Path      string
	Bytes     []byte
	Revision  Revision
	Reference *Reference
	View      DocumentView
}

func NewRawWorkflow(
	path string,
	source []byte,
	revision Revision,
	reference *Reference,
	view DocumentView,
) RawWorkflow {
	return RawWorkflow{
		Path:      path,
		Bytes:     bytesClone(source),
		Revision:  revision,
		Reference: referenceClone(reference),
		View:      view,
	}
}

type DocumentView interface {
	Lookup(path string) (any, bool)
	Has(path string) bool
}

type Resolution struct {
	Reference   Reference
	Inferred    bool
	Candidates  []Reference
	Diagnostics []Diagnostic
}

type PluginSchema struct {
	Provider          string
	PluginVersion     string
	MetadataAvailable bool
	Operations        []pluginmodel.OperationSchema
	Diagnostics       []Diagnostic
}

type Resolver struct {
	artifacts []Artifact
}

func NewResolver(artifacts []Artifact) (*Resolver, error) {
	owned := make([]Artifact, len(artifacts))
	seen := make(map[Reference]struct{}, len(artifacts))
	for i := range artifacts {
		artifact := cloneArtifact(&artifacts[i])
		if err := artifact.VerifyDigest(); err != nil {
			return nil, fmt.Errorf("invalid schema artifact %s: %w", artifact.Reference, err)
		}
		if _, ok := seen[artifact.Reference]; ok {
			return nil, fmt.Errorf("duplicate schema artifact %s", artifact.Reference)
		}
		seen[artifact.Reference] = struct{}{}
		owned[i] = artifact
	}
	sortArtifacts(owned)
	return &Resolver{artifacts: owned}, nil
}

func (r *Resolver) ResolveExact(ref Reference) (Artifact, error) {
	if err := ref.Validate(); err != nil {
		return Artifact{}, err
	}
	if r == nil {
		return Artifact{}, &UnsupportedVersionError{Reference: ref}
	}

	supported := make([]Reference, 0, len(r.artifacts))
	for i := range r.artifacts {
		artifact := r.artifacts[i]
		if artifact.Reference.ID != ref.ID {
			continue
		}
		supported = append(supported, artifact.Reference)
		if artifact.Reference == ref {
			return cloneArtifact(&artifact), nil
		}
	}
	return Artifact{}, &UnsupportedVersionError{Reference: ref, Supported: referencesClone(supported)}
}

func (r *Resolver) Infer(validate func(Artifact) []Diagnostic) (Resolution, error) {
	if validate == nil {
		return Resolution{}, errors.New("schema validator is required")
	}
	if r == nil {
		return Resolution{}, errors.New("schema resolver is nil")
	}

	candidates := make([]Reference, 0, len(r.artifacts))
	var selectedDiagnostics []Diagnostic
	for i := range r.artifacts {
		artifact := cloneArtifact(&r.artifacts[i])
		diagnostics := validate(artifact)
		if diagnosticsHaveErrors(diagnostics) {
			continue
		}
		candidates = append(candidates, artifact.Reference)
		if len(candidates) == 1 {
			selectedDiagnostics = diagnosticsClone(diagnostics)
		}
	}

	sortReferences(candidates)
	switch len(candidates) {
	case 0:
		return Resolution{}, errors.New("workflow does not match any supported schema version")
	case 1:
		return Resolution{
			Reference: candidates[0], Inferred: true,
			Candidates: referencesClone(candidates), Diagnostics: selectedDiagnostics,
		}, nil
	default:
		versions := referenceVersions(candidates)
		return Resolution{}, &AmbiguousVersionError{
			Candidates: referencesClone(candidates),
			Diagnostics: []Diagnostic{{
				Path: "schema", Severity: SeverityError, Code: DiagnosticCode("schema_ambiguous_version"),
				Message:      "workflow matches multiple schema versions: " + strings.Join(versions, ", "),
				ManualAction: "declare one of the matching schema versions explicitly",
			}},
		}
	}
}

type InvalidReferenceError struct {
	ID      string
	Version string
	Reason  string
}

func (e *InvalidReferenceError) Error() string {
	return "invalid schema reference: " + e.Reason
}

type UnsupportedVersionError struct {
	Reference Reference
	Supported []Reference
}

func (e *UnsupportedVersionError) Error() string {
	return "schema " + e.Reference.String() + " is not supported locally"
}

type AmbiguousVersionError struct {
	Candidates  []Reference
	Diagnostics []Diagnostic
}

func (e *AmbiguousVersionError) Error() string {
	candidates := referencesClone(e.Candidates)
	sortReferences(candidates)
	return "workflow matches multiple schema versions: " + strings.Join(referenceVersions(candidates), ", ")
}

type InvalidRevisionError struct {
	Value string
}

func (e *InvalidRevisionError) Error() string {
	return "invalid source revision: expected 64 lowercase hexadecimal characters"
}

type StaleRevisionError struct {
	Expected Revision
	Actual   Revision
}

func (e *StaleRevisionError) Error() string {
	return "source revision changed: expected " + string(e.Expected) + ", got " + string(e.Actual)
}

// DiagnosticForError maps schema contract errors to safe, structured diagnostics.
// It deliberately includes only schema identities, YAML paths, codes, messages,
// and manual actions; workflow content and migrated values are never inspected.
func DiagnosticForError(err error) (Diagnostic, bool) {
	var invalid *InvalidReferenceError
	if errors.As(err, &invalid) {
		return invalidReferenceDiagnostic(invalid), true
	}

	var unsupported *UnsupportedVersionError
	if errors.As(err, &unsupported) {
		return Diagnostic{
			Path:         "schema.version",
			Severity:     SeverityError,
			Code:         DiagnosticCode("schema_unsupported_version"),
			Message:      unsupported.Error(),
			ManualAction: "use a schema version supported by this AWF installation",
		}, true
	}

	var unavailable *MigrationUnavailableError
	if errors.As(err, &unavailable) {
		return Diagnostic{
			Path:         "schema.version",
			Severity:     SeverityError,
			Code:         DiagnosticCode("schema_migration_unavailable"),
			Message:      unavailable.Error(),
			ManualAction: "choose a target schema version with an available migration path",
		}, true
	}

	return Diagnostic{}, false
}

func bytesClone(value []byte) []byte {
	return slices.Clone(value)
}

func referenceClone(reference *Reference) *Reference {
	if reference == nil {
		return nil
	}
	cloned := *reference
	return &cloned
}

func canonicalJSON(source []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(source))
	decoder.UseNumber()

	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, errors.New("canonical schema artifact must contain valid JSON")
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return nil, err
	}

	canonical, err := json.Marshal(value)
	if err != nil {
		return nil, errors.New("canonical schema artifact could not be serialized")
	}
	return canonical, nil
}

func ensureJSONEOF(decoder *json.Decoder) error {
	var trailing any
	if err := decoder.Decode(&trailing); errors.Is(err, io.EOF) {
		return nil
	}
	return errors.New("canonical schema artifact must contain exactly one JSON value")
}

func invalidReferenceDiagnostic(err *InvalidReferenceError) Diagnostic {
	path := "schema.version"
	code := DiagnosticCode("schema_reference_malformed")
	manualAction := "declare a valid semantic schema version"
	if strings.TrimSpace(err.ID) == "" {
		path = "schema.id"
		code = DiagnosticCode("schema_reference_empty")
		manualAction = "declare the schema ID"
	} else if strings.TrimSpace(err.Version) == "" {
		code = DiagnosticCode("schema_reference_empty")
		manualAction = "declare the schema version"
	}

	return Diagnostic{
		Path:         path,
		Severity:     SeverityError,
		Code:         code,
		Message:      err.Error(),
		ManualAction: manualAction,
	}
}

func cloneArtifact(artifact *Artifact) Artifact {
	cloned := *artifact
	cloned.Content = bytesClone(artifact.Content)
	return cloned
}

func diagnosticsClone(diagnostics []Diagnostic) []Diagnostic {
	return slices.Clone(diagnostics)
}

func referencesClone(references []Reference) []Reference {
	return slices.Clone(references)
}

func digest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func diagnosticsHaveErrors(diagnostics []Diagnostic) bool {
	return slices.ContainsFunc(diagnostics, func(diagnostic Diagnostic) bool {
		return diagnostic.Severity == SeverityError
	})
}

func sortArtifacts(artifacts []Artifact) {
	slices.SortFunc(artifacts, func(left, right Artifact) int {
		if left.Reference.ID < right.Reference.ID {
			return -1
		}
		if left.Reference.ID > right.Reference.ID {
			return 1
		}
		return left.Reference.Version.Compare(right.Reference.Version)
	})
}

func sortReferences(references []Reference) {
	slices.SortFunc(references, func(left, right Reference) int {
		if left.ID < right.ID {
			return -1
		}
		if left.ID > right.ID {
			return 1
		}
		return left.Version.Compare(right.Version)
	})
}

func referenceVersions(references []Reference) []string {
	versions := make([]string, len(references))
	for i := range references {
		versions[i] = references[i].Version.String()
	}
	return versions
}
