package pluginmgr

import (
	"errors"
	"fmt"
	"io"
	"os"

	"gopkg.in/yaml.v3"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
)

// ManifestParseError represents an error during plugin manifest parsing.
type ManifestParseError struct {
	File    string // file path
	Field   string // field path (e.g., "config.webhook_url")
	Message string // error message
	Cause   error  // underlying error
}

// Error implements the error interface.
func (e *ManifestParseError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("%s: %s: %s", e.File, e.Field, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.File, e.Message)
}

// Unwrap returns the underlying error.
func (e *ManifestParseError) Unwrap() error {
	return e.Cause
}

// NewManifestParseError creates a new ManifestParseError with field and message.
func NewManifestParseError(file, field, message string) *ManifestParseError {
	return &ManifestParseError{
		File:    file,
		Field:   field,
		Message: message,
	}
}

// WrapManifestParseError wraps an existing error as a ManifestParseError.
func WrapManifestParseError(file string, cause error) *ManifestParseError {
	return &ManifestParseError{
		File:    file,
		Message: cause.Error(),
		Cause:   cause,
	}
}

type redactedManifestCause struct {
	cause error
}

func (e *redactedManifestCause) Error() string {
	return "invalid plugin manifest"
}

func (e *redactedManifestCause) Unwrap() error {
	return e.cause
}

type manifestMappingError struct {
	field   string
	message string
	cause   error
}

func (e *manifestMappingError) Error() string {
	return e.message
}

func (e *manifestMappingError) Unwrap() error {
	return e.cause
}

type delegationYAMLDecodeError struct {
	field string
	cause error
}

func (e *delegationYAMLDecodeError) Error() string {
	return "invalid delegation field"
}

func (e *delegationYAMLDecodeError) Unwrap() error {
	return e.cause
}

func newRedactedManifestParseError(source, field, message string, cause error) *ManifestParseError {
	return &ManifestParseError{
		File:    source,
		Field:   field,
		Message: message,
		Cause:   &redactedManifestCause{cause: cause},
	}
}

// yamlEvents is the YAML representation of the events section in a plugin manifest.
type yamlEvents struct {
	Subscribe []string `yaml:"subscribe"`
	Emit      []string `yaml:"emit"`
}

type yamlDelegation struct {
	Allow []string `yaml:"allow"`
}

func (d *yamlDelegation) UnmarshalYAML(node *yaml.Node) error {
	type plainDelegation yamlDelegation

	var decoded plainDelegation
	if err := node.Decode(&decoded); err != nil {
		field := "delegation.allow"
		if node.Kind != yaml.MappingNode {
			field = "delegation"
		}

		return &delegationYAMLDecodeError{field: field, cause: err}
	}

	*d = yamlDelegation(decoded)

	return nil
}

// yamlManifest is the YAML representation of a plugin manifest.
type yamlManifest struct {
	Name         string                     `yaml:"name"`
	Version      string                     `yaml:"version"`
	Description  string                     `yaml:"description"`
	AWFVersion   string                     `yaml:"awf_version"`
	Author       string                     `yaml:"author"`
	License      string                     `yaml:"license"`
	Homepage     string                     `yaml:"homepage"`
	Capabilities []string                   `yaml:"capabilities"`
	Config       map[string]yamlConfigField `yaml:"config"`
	Events       yamlEvents                 `yaml:"events"`
	Delegation   *yamlDelegation            `yaml:"delegation"`
}

// yamlConfigField is the YAML representation of a plugin configuration field.
type yamlConfigField struct {
	Type        string   `yaml:"type"`
	Required    bool     `yaml:"required"`
	Default     any      `yaml:"default"`
	Description string   `yaml:"description"`
	Enum        []string `yaml:"enum"`
}

// ManifestParser parses plugin manifests from YAML files.
type ManifestParser struct{}

// NewManifestParser creates a new ManifestParser.
func NewManifestParser() *ManifestParser {
	return &ManifestParser{}
}

// ParseFile reads and parses a plugin manifest from a file path.
func (p *ManifestParser) ParseFile(path string) (*pluginmodel.Manifest, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, WrapManifestParseError(path, err)
	}
	defer file.Close()

	return p.parse(file, path)
}

// Parse reads and parses a plugin manifest from an io.Reader.
func (p *ManifestParser) Parse(r io.Reader) (*pluginmodel.Manifest, error) {
	return p.parse(r, "<reader>")
}

// parse is the internal implementation that parses from a reader with a source identifier.
func (p *ManifestParser) parse(r io.Reader, source string) (*pluginmodel.Manifest, error) {
	data, readErr := io.ReadAll(r)
	if readErr != nil {
		return nil, WrapManifestParseError(source, readErr)
	}

	if len(data) == 0 {
		return nil, NewManifestParseError(source, "", "empty manifest file")
	}

	var yamlM yamlManifest
	if decodeErr := yaml.Unmarshal(data, &yamlM); decodeErr != nil {
		var delegationErr *delegationYAMLDecodeError
		if errors.As(decodeErr, &delegationErr) {
			return nil, newRedactedManifestParseError(
				source,
				delegationErr.field,
				"invalid delegation field type",
				delegationErr.cause,
			)
		}

		return nil, WrapManifestParseError(source, decodeErr)
	}

	// Validate required fields
	if validationErr := validateYAMLManifest(&yamlM, source); validationErr != nil {
		return nil, validationErr
	}

	manifest, conversionErr := mapToDomain(&yamlM)
	if conversionErr == nil {
		return manifest, nil
	}

	var mappingErr *manifestMappingError
	if errors.As(conversionErr, &mappingErr) {
		return nil, newRedactedManifestParseError(
			source,
			mappingErr.field,
			mappingErr.message,
			mappingErr.cause,
		)
	}

	return nil, WrapManifestParseError(source, conversionErr)
}

// validateYAMLManifest checks that all required fields are present.
func validateYAMLManifest(m *yamlManifest, source string) error {
	if m.Name == "" {
		return NewManifestParseError(source, "name", "required field missing")
	}
	if m.Version == "" {
		return NewManifestParseError(source, "version", "required field missing")
	}
	if m.AWFVersion == "" {
		return NewManifestParseError(source, "awf_version", "required field missing")
	}
	return nil
}

// mapToDomain converts a yamlManifest to a domain Manifest.
func mapToDomain(m *yamlManifest) (*pluginmodel.Manifest, error) {
	manifest := &pluginmodel.Manifest{
		Name:         m.Name,
		Version:      m.Version,
		Description:  m.Description,
		AWFVersion:   m.AWFVersion,
		Author:       m.Author,
		License:      m.License,
		Homepage:     m.Homepage,
		Capabilities: m.Capabilities,
	}

	if len(m.Config) > 0 {
		manifest.Config = make(map[string]pluginmodel.ConfigField, len(m.Config))
		for name, field := range m.Config {
			manifest.Config[name] = pluginmodel.ConfigField{
				Type:        field.Type,
				Required:    field.Required,
				Default:     field.Default,
				Description: field.Description,
				Enum:        field.Enum,
			}
		}
	}

	manifest.Events = pluginmodel.ManifestEvents{
		Subscribe: m.Events.Subscribe,
		Emit:      m.Events.Emit,
	}
	if m.Delegation != nil {
		manifest.Delegation.Allow = make([]pluginmodel.QualifiedOperation, 0, len(m.Delegation.Allow))
		for i, rawRule := range m.Delegation.Allow {
			rule, err := pluginmodel.ParseQualifiedOperation(rawRule)
			if err != nil {
				return nil, &manifestMappingError{
					field:   fmt.Sprintf("delegation.allow[%d]", i),
					message: "invalid delegation allow rule",
					cause:   err,
				}
			}

			manifest.Delegation.Allow = append(manifest.Delegation.Allow, rule)
		}
	}

	if m.Delegation != nil || manifest.HasCapability(pluginmodel.CapabilityDelegation) {
		if err := manifest.Validate(); err != nil {
			field := "manifest"
			message := "invalid plugin manifest"
			if len(manifest.Delegation.Allow) > 0 &&
				!manifest.HasCapability(pluginmodel.CapabilityDelegation) {
				field = "delegation.allow"
				message = "delegation capability required"
			}

			return nil, &manifestMappingError{
				field:   field,
				message: message,
				cause:   err,
			}
		}
	}

	return manifest, nil
}
