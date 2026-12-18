package errors_test

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/awf-project/cli/internal/domain/errors"
	"github.com/awf-project/cli/internal/domain/ports"
	"github.com/awf-project/cli/internal/domain/schema"
	"github.com/awf-project/cli/internal/domain/workflow"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type schemaPortFake struct{}

func (*schemaPortFake) ListSchemas(context.Context) ([]schema.Artifact, error) {
	return nil, nil
}

func (*schemaPortFake) GetSchema(context.Context, schema.Reference) (schema.Artifact, error) {
	return schema.Artifact{}, nil
}

func (*schemaPortFake) ListPluginSchemas(context.Context) ([]schema.PluginSchema, []schema.Diagnostic, error) {
	return nil, nil, nil
}

func (*schemaPortFake) OpenRawWorkflow(context.Context, string) (schema.RawWorkflow, error) {
	return schema.RawWorkflow{}, nil
}

func (*schemaPortFake) RenderMigration(
	context.Context,
	schema.RawWorkflow,
	[]schema.Edit,
) (schema.MigrationPreview, error) {
	return schema.MigrationPreview{}, nil
}

func (*schemaPortFake) CompareAndSave(
	context.Context,
	string,
	schema.Revision,
	[]byte,
) (schema.Revision, error) {
	return "", nil
}

func (*schemaPortFake) OpenWorkflow(
	context.Context,
	ports.SchemaOpenRequest,
) (ports.SchemaOpenResult, error) {
	return ports.SchemaOpenResult{}, nil
}

func (*schemaPortFake) PreviewMigration(
	context.Context,
	ports.MigrationPreviewRequest,
) (schema.MigrationPreview, error) {
	return schema.MigrationPreview{}, nil
}

func (*schemaPortFake) SaveMigration(
	context.Context,
	ports.MigrationSaveRequest,
) (ports.MigrationSaveResult, error) {
	return ports.MigrationSaveResult{}, nil
}

type workflowSchemaInterpreterFake func(
	context.Context,
	schema.Artifact,
	string,
	[]byte,
) (*workflow.Workflow, []schema.Diagnostic, error)

func (fake workflowSchemaInterpreterFake) ValidateAndDecodeWorkflow(
	ctx context.Context,
	artifact schema.Artifact,
	path string,
	source []byte,
) (*workflow.Workflow, []schema.Diagnostic, error) {
	return fake(ctx, artifact, path, source)
}

func interpretBeforeSemanticValidation(
	ctx context.Context,
	interpreter ports.WorkflowSchemaInterpreter,
	artifact schema.Artifact,
	path string,
	source []byte,
	validateSemantic func(*workflow.Workflow),
) (*workflow.Workflow, []schema.Diagnostic, error) {
	decoded, diagnostics, err := interpreter.ValidateAndDecodeWorkflow(ctx, artifact, path, source)
	if err != nil {
		return decoded, diagnostics, err
	}
	for _, diagnostic := range diagnostics {
		if diagnostic.Severity == schema.SeverityError {
			return decoded, diagnostics, nil
		}
	}
	validateSemantic(decoded)
	return decoded, diagnostics, nil
}

var (
	_ ports.SchemaCatalogue           = (*schemaPortFake)(nil)
	_ ports.PluginSchemaProvider      = (*schemaPortFake)(nil)
	_ ports.RawWorkflowRepository     = (*schemaPortFake)(nil)
	_ ports.SchemaFacade              = (*schemaPortFake)(nil)
	_ ports.WorkflowSchemaInterpreter = workflowSchemaInterpreterFake(nil)
)

type schemaTaxonomyCause struct {
	kind string
}

func (cause *schemaTaxonomyCause) Error() string {
	return cause.kind
}

func TestErrorCodeConstants_USER_Category(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected string
	}{
		{
			name:     "ErrorCodeUserInputMissingFile",
			code:     errors.ErrorCodeUserInputMissingFile,
			expected: "USER.INPUT.MISSING_FILE",
		},
		{
			name:     "ErrorCodeUserInputInvalidFormat",
			code:     errors.ErrorCodeUserInputInvalidFormat,
			expected: "USER.INPUT.INVALID_FORMAT",
		},
		{
			name:     "ErrorCodeUserInputValidationFailed",
			code:     errors.ErrorCodeUserInputValidationFailed,
			expected: "USER.INPUT.VALIDATION_FAILED",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NotEmpty(t, string(tt.code))
			assert.Equal(t, tt.expected, string(tt.code))
		})
	}
}

func TestErrorCodeConstants_WORKFLOW_Category(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected string
	}{
		{
			name:     "ErrorCodeWorkflowParseYAMLSyntax",
			code:     errors.ErrorCodeWorkflowParseYAMLSyntax,
			expected: "WORKFLOW.PARSE.YAML_SYNTAX",
		},
		{
			name:     "ErrorCodeWorkflowParseUnknownField",
			code:     errors.ErrorCodeWorkflowParseUnknownField,
			expected: "WORKFLOW.PARSE.UNKNOWN_FIELD",
		},
		{
			name:     "ErrorCodeWorkflowValidationCycleDetected",
			code:     errors.ErrorCodeWorkflowValidationCycleDetected,
			expected: "WORKFLOW.VALIDATION.CYCLE_DETECTED",
		},
		{
			name:     "ErrorCodeWorkflowValidationMissingState",
			code:     errors.ErrorCodeWorkflowValidationMissingState,
			expected: "WORKFLOW.VALIDATION.MISSING_STATE",
		},
		{
			name:     "ErrorCodeWorkflowValidationInvalidTransition",
			code:     errors.ErrorCodeWorkflowValidationInvalidTransition,
			expected: "WORKFLOW.VALIDATION.INVALID_TRANSITION",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NotEmpty(t, string(tt.code))
			assert.Equal(t, tt.expected, string(tt.code))
		})
	}
}

func TestErrorCodeConstants_EXECUTION_Category(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected string
	}{
		{
			name:     "ErrorCodeExecutionCommandFailed",
			code:     errors.ErrorCodeExecutionCommandFailed,
			expected: "EXECUTION.COMMAND.FAILED",
		},
		{
			name:     "ErrorCodeExecutionCommandTimeout",
			code:     errors.ErrorCodeExecutionCommandTimeout,
			expected: "EXECUTION.COMMAND.TIMEOUT",
		},
		{
			name:     "ErrorCodeExecutionParallelPartialFailure",
			code:     errors.ErrorCodeExecutionParallelPartialFailure,
			expected: "EXECUTION.PARALLEL.PARTIAL_FAILURE",
		},
		{
			name:     "ErrorCodeExecutionPluginDisabled",
			code:     errors.ErrorCodeExecutionPluginDisabled,
			expected: "EXECUTION.PLUGIN.DISABLED",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NotEmpty(t, string(tt.code))
			assert.Equal(t, tt.expected, string(tt.code))
		})
	}
}

func TestErrorCodeConstants_SYSTEM_Category(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected string
	}{
		{
			name:     "ErrorCodeSystemIOReadFailed",
			code:     errors.ErrorCodeSystemIOReadFailed,
			expected: "SYSTEM.IO.READ_FAILED",
		},
		{
			name:     "ErrorCodeSystemIOWriteFailed",
			code:     errors.ErrorCodeSystemIOWriteFailed,
			expected: "SYSTEM.IO.WRITE_FAILED",
		},
		{
			name:     "ErrorCodeSystemIOPermissionDenied",
			code:     errors.ErrorCodeSystemIOPermissionDenied,
			expected: "SYSTEM.IO.PERMISSION_DENIED",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NotEmpty(t, string(tt.code))
			assert.Equal(t, tt.expected, string(tt.code))
		})
	}
}

func TestErrorCodeConstants_AllValid(t *testing.T) {
	// Verify all constants follow CATEGORY.SUBCATEGORY.SPECIFIC format
	allCodes := []errors.ErrorCode{
		// USER category
		errors.ErrorCodeUserInputMissingFile,
		errors.ErrorCodeUserInputInvalidFormat,
		errors.ErrorCodeUserInputValidationFailed,
		errors.ErrorCodeUserUpgradeVersionNotFound,
		errors.ErrorCodeUserUpgradeAlreadyLatest,
		// WORKFLOW category
		errors.ErrorCodeWorkflowParseYAMLSyntax,
		errors.ErrorCodeWorkflowParseUnknownField,
		errors.ErrorCodeWorkflowValidationCycleDetected,
		errors.ErrorCodeWorkflowValidationMissingState,
		errors.ErrorCodeWorkflowValidationInvalidTransition,
		// EXECUTION category
		errors.ErrorCodeExecutionCommandFailed,
		errors.ErrorCodeExecutionCommandTimeout,
		errors.ErrorCodeExecutionParallelPartialFailure,
		errors.ErrorCodeExecutionPluginDisabled,
		// SYSTEM category
		errors.ErrorCodeSystemIOReadFailed,
		errors.ErrorCodeSystemIOWriteFailed,
		errors.ErrorCodeSystemIOPermissionDenied,
		errors.ErrorCodeSystemUpgradeChecksumMismatch,
		errors.ErrorCodeSystemUpgradeBinaryReplaceFailed,
		errors.ErrorCodeSystemUpgradeDownloadFailed,
	}

	for _, code := range allCodes {
		t.Run(string(code), func(t *testing.T) {
			assert.True(t, code.IsValid(), "code %s should be valid", code)
		})
	}
}

func TestErrorCodeConstants_UniqueValues(t *testing.T) {
	// Verify no duplicate error codes exist
	allCodes := []errors.ErrorCode{
		errors.ErrorCodeUserInputMissingFile,
		errors.ErrorCodeUserInputInvalidFormat,
		errors.ErrorCodeUserInputValidationFailed,
		errors.ErrorCodeUserUpgradeVersionNotFound,
		errors.ErrorCodeUserUpgradeAlreadyLatest,
		errors.ErrorCodeWorkflowParseYAMLSyntax,
		errors.ErrorCodeWorkflowParseUnknownField,
		errors.ErrorCodeWorkflowValidationCycleDetected,
		errors.ErrorCodeWorkflowValidationMissingState,
		errors.ErrorCodeWorkflowValidationInvalidTransition,
		errors.ErrorCodeExecutionCommandFailed,
		errors.ErrorCodeExecutionCommandTimeout,
		errors.ErrorCodeExecutionParallelPartialFailure,
		errors.ErrorCodeExecutionPluginDisabled,
		errors.ErrorCodeSystemIOReadFailed,
		errors.ErrorCodeSystemIOWriteFailed,
		errors.ErrorCodeSystemIOPermissionDenied,
		errors.ErrorCodeSystemUpgradeChecksumMismatch,
		errors.ErrorCodeSystemUpgradeBinaryReplaceFailed,
		errors.ErrorCodeSystemUpgradeDownloadFailed,
	}

	seen := make(map[string]bool)
	for _, code := range allCodes {
		strCode := string(code)
		assert.False(t, seen[strCode], "duplicate error code: %s", strCode)
		seen[strCode] = true
	}
}

func TestErrorCode_Category_HappyPath(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected string
	}{
		{
			name:     "USER category",
			code:     errors.ErrorCodeUserInputMissingFile,
			expected: "USER",
		},
		{
			name:     "WORKFLOW category",
			code:     errors.ErrorCodeWorkflowParseYAMLSyntax,
			expected: "WORKFLOW",
		},
		{
			name:     "EXECUTION category",
			code:     errors.ErrorCodeExecutionCommandFailed,
			expected: "EXECUTION",
		},
		{
			name:     "SYSTEM category",
			code:     errors.ErrorCodeSystemIOReadFailed,
			expected: "SYSTEM",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.code.Category())
		})
	}
}

func TestErrorCode_Category_EdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected string
	}{
		{
			name:     "empty code",
			code:     errors.ErrorCode(""),
			expected: "",
		},
		{
			name:     "no dots - single word",
			code:     errors.ErrorCode("CATEGORY"),
			expected: "CATEGORY",
		},
		{
			name:     "one dot - two parts",
			code:     errors.ErrorCode("CATEGORY.SUBCATEGORY"),
			expected: "CATEGORY",
		},
		{
			name:     "multiple dots - many parts",
			code:     errors.ErrorCode("CATEGORY.SUB.SPECIFIC.EXTRA"),
			expected: "CATEGORY",
		},
		{
			name:     "leading dot",
			code:     errors.ErrorCode(".SUBCATEGORY.SPECIFIC"),
			expected: "",
		},
		{
			name:     "trailing dot",
			code:     errors.ErrorCode("CATEGORY.SUBCATEGORY."),
			expected: "CATEGORY",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.code.Category())
		})
	}
}

func TestErrorCode_Subcategory_HappyPath(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected string
	}{
		{
			name:     "INPUT subcategory",
			code:     errors.ErrorCodeUserInputMissingFile,
			expected: "INPUT",
		},
		{
			name:     "PARSE subcategory",
			code:     errors.ErrorCodeWorkflowParseYAMLSyntax,
			expected: "PARSE",
		},
		{
			name:     "VALIDATION subcategory",
			code:     errors.ErrorCodeWorkflowValidationCycleDetected,
			expected: "VALIDATION",
		},
		{
			name:     "COMMAND subcategory",
			code:     errors.ErrorCodeExecutionCommandFailed,
			expected: "COMMAND",
		},
		{
			name:     "PARALLEL subcategory",
			code:     errors.ErrorCodeExecutionParallelPartialFailure,
			expected: "PARALLEL",
		},
		{
			name:     "IO subcategory",
			code:     errors.ErrorCodeSystemIOReadFailed,
			expected: "IO",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.code.Subcategory())
		})
	}
}

func TestErrorCode_Subcategory_EdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected string
	}{
		{
			name:     "empty code",
			code:     errors.ErrorCode(""),
			expected: "",
		},
		{
			name:     "no dots - single word",
			code:     errors.ErrorCode("CATEGORY"),
			expected: "",
		},
		{
			name:     "one dot - two parts",
			code:     errors.ErrorCode("CATEGORY.SUBCATEGORY"),
			expected: "SUBCATEGORY",
		},
		{
			name:     "multiple dots - many parts",
			code:     errors.ErrorCode("CATEGORY.SUB.SPECIFIC.EXTRA"),
			expected: "SUB",
		},
		{
			name:     "leading dot",
			code:     errors.ErrorCode(".SUBCATEGORY.SPECIFIC"),
			expected: "SUBCATEGORY",
		},
		{
			name:     "middle empty part",
			code:     errors.ErrorCode("CATEGORY..SPECIFIC"),
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.code.Subcategory())
		})
	}
}

func TestErrorCode_Specific_HappyPath(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected string
	}{
		{
			name:     "MISSING_FILE specific",
			code:     errors.ErrorCodeUserInputMissingFile,
			expected: "MISSING_FILE",
		},
		{
			name:     "INVALID_FORMAT specific",
			code:     errors.ErrorCodeUserInputInvalidFormat,
			expected: "INVALID_FORMAT",
		},
		{
			name:     "YAML_SYNTAX specific",
			code:     errors.ErrorCodeWorkflowParseYAMLSyntax,
			expected: "YAML_SYNTAX",
		},
		{
			name:     "CYCLE_DETECTED specific",
			code:     errors.ErrorCodeWorkflowValidationCycleDetected,
			expected: "CYCLE_DETECTED",
		},
		{
			name:     "FAILED specific",
			code:     errors.ErrorCodeExecutionCommandFailed,
			expected: "FAILED",
		},
		{
			name:     "PERMISSION_DENIED specific",
			code:     errors.ErrorCodeSystemIOPermissionDenied,
			expected: "PERMISSION_DENIED",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.code.Specific())
		})
	}
}

func TestErrorCode_Specific_EdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected string
	}{
		{
			name:     "empty code",
			code:     errors.ErrorCode(""),
			expected: "",
		},
		{
			name:     "no dots - single word",
			code:     errors.ErrorCode("CATEGORY"),
			expected: "",
		},
		{
			name:     "one dot - two parts",
			code:     errors.ErrorCode("CATEGORY.SUBCATEGORY"),
			expected: "",
		},
		{
			name:     "two dots - three parts (valid)",
			code:     errors.ErrorCode("CATEGORY.SUBCATEGORY.SPECIFIC"),
			expected: "SPECIFIC",
		},
		{
			name:     "multiple dots - many parts",
			code:     errors.ErrorCode("CATEGORY.SUB.SPECIFIC.EXTRA"),
			expected: "SPECIFIC",
		},
		{
			name:     "trailing dot",
			code:     errors.ErrorCode("CATEGORY.SUBCATEGORY."),
			expected: "",
		},
		{
			name:     "last part empty",
			code:     errors.ErrorCode("CATEGORY.SUBCATEGORY.."),
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.code.Specific())
		})
	}
}

func TestErrorCode_IsValid_HappyPath(t *testing.T) {
	tests := []struct {
		name string
		code errors.ErrorCode
	}{
		{
			name: "USER.INPUT.MISSING_FILE",
			code: errors.ErrorCodeUserInputMissingFile,
		},
		{
			name: "WORKFLOW.PARSE.YAML_SYNTAX",
			code: errors.ErrorCodeWorkflowParseYAMLSyntax,
		},
		{
			name: "EXECUTION.COMMAND.FAILED",
			code: errors.ErrorCodeExecutionCommandFailed,
		},
		{
			name: "SYSTEM.IO.READ_FAILED",
			code: errors.ErrorCodeSystemIOReadFailed,
		},
		{
			name: "custom valid code",
			code: errors.ErrorCode("CUSTOM.CATEGORY.ERROR"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.True(t, tt.code.IsValid())
		})
	}
}

func TestErrorCode_IsValid_InvalidFormats(t *testing.T) {
	tests := []struct {
		name   string
		code   errors.ErrorCode
		reason string
	}{
		{
			name:   "empty string",
			code:   errors.ErrorCode(""),
			reason: "empty code should be invalid",
		},
		{
			name:   "no dots",
			code:   errors.ErrorCode("USERERROR"),
			reason: "missing hierarchy",
		},
		{
			name:   "one dot only",
			code:   errors.ErrorCode("USER.INPUT"),
			reason: "missing specific part",
		},
		{
			name:   "too many dots",
			code:   errors.ErrorCode("USER.INPUT.MISSING.FILE"),
			reason: "too many hierarchy levels",
		},
		{
			name:   "leading dot",
			code:   errors.ErrorCode(".INPUT.MISSING_FILE"),
			reason: "empty category",
		},
		{
			name:   "middle empty",
			code:   errors.ErrorCode("USER..MISSING_FILE"),
			reason: "empty subcategory",
		},
		{
			name:   "trailing dot",
			code:   errors.ErrorCode("USER.INPUT."),
			reason: "empty specific",
		},
		{
			name:   "all dots",
			code:   errors.ErrorCode(".."),
			reason: "all parts empty",
		},
		{
			name:   "single dot",
			code:   errors.ErrorCode("."),
			reason: "single separator only",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.False(t, tt.code.IsValid(), tt.reason)
		})
	}
}

func TestErrorCode_ExitCode_HappyPath(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected int
	}{
		{
			name:     "USER category maps to exit code 1",
			code:     errors.ErrorCodeUserInputMissingFile,
			expected: 1,
		},
		{
			name:     "WORKFLOW category maps to exit code 2",
			code:     errors.ErrorCodeWorkflowParseYAMLSyntax,
			expected: 2,
		},
		{
			name:     "EXECUTION category maps to exit code 3",
			code:     errors.ErrorCodeExecutionCommandFailed,
			expected: 3,
		},
		{
			name:     "SYSTEM category maps to exit code 4",
			code:     errors.ErrorCodeSystemIOReadFailed,
			expected: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.code.ExitCode())
		})
	}
}

func TestErrorCode_ExitCode_AllConstants(t *testing.T) {
	// Verify all USER codes map to exit code 1
	userCodes := []errors.ErrorCode{
		errors.ErrorCodeUserInputMissingFile,
		errors.ErrorCodeUserInputInvalidFormat,
		errors.ErrorCodeUserInputValidationFailed,
		errors.ErrorCodeUserUpgradeVersionNotFound,
		errors.ErrorCodeUserUpgradeAlreadyLatest,
	}
	for _, code := range userCodes {
		t.Run(string(code), func(t *testing.T) {
			assert.Equal(t, 1, code.ExitCode(), "USER category should map to exit code 1")
		})
	}

	// Verify all WORKFLOW codes map to exit code 2
	workflowCodes := []errors.ErrorCode{
		errors.ErrorCodeWorkflowParseYAMLSyntax,
		errors.ErrorCodeWorkflowParseUnknownField,
		errors.ErrorCodeWorkflowValidationCycleDetected,
		errors.ErrorCodeWorkflowValidationMissingState,
		errors.ErrorCodeWorkflowValidationInvalidTransition,
	}
	for _, code := range workflowCodes {
		t.Run(string(code), func(t *testing.T) {
			assert.Equal(t, 2, code.ExitCode(), "WORKFLOW category should map to exit code 2")
		})
	}

	// Verify all EXECUTION codes map to exit code 3
	executionCodes := []errors.ErrorCode{
		errors.ErrorCodeExecutionCommandFailed,
		errors.ErrorCodeExecutionCommandTimeout,
		errors.ErrorCodeExecutionParallelPartialFailure,
	}
	for _, code := range executionCodes {
		t.Run(string(code), func(t *testing.T) {
			assert.Equal(t, 3, code.ExitCode(), "EXECUTION category should map to exit code 3")
		})
	}

	// Verify all SYSTEM codes map to exit code 4
	systemCodes := []errors.ErrorCode{
		errors.ErrorCodeSystemIOReadFailed,
		errors.ErrorCodeSystemIOWriteFailed,
		errors.ErrorCodeSystemIOPermissionDenied,
		errors.ErrorCodeSystemUpgradeChecksumMismatch,
		errors.ErrorCodeSystemUpgradeBinaryReplaceFailed,
		errors.ErrorCodeSystemUpgradeDownloadFailed,
	}
	for _, code := range systemCodes {
		t.Run(string(code), func(t *testing.T) {
			assert.Equal(t, 4, code.ExitCode(), "SYSTEM category should map to exit code 4")
		})
	}
}

func TestErrorCode_ExitCode_EdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected int
		reason   string
	}{
		{
			name:     "empty code defaults to 1",
			code:     errors.ErrorCode(""),
			expected: 1,
			reason:   "empty category defaults to user error",
		},
		{
			name:     "invalid format defaults to 1",
			code:     errors.ErrorCode("INVALID"),
			expected: 1,
			reason:   "single word defaults to user error",
		},
		{
			name:     "unknown category defaults to 1",
			code:     errors.ErrorCode("UNKNOWN.SUB.SPECIFIC"),
			expected: 1,
			reason:   "unrecognized category defaults to user error",
		},
		{
			name:     "lowercase category defaults to 1",
			code:     errors.ErrorCode("user.input.missing"),
			expected: 1,
			reason:   "case-sensitive category check, 'user' != 'USER'",
		},
		{
			name:     "mixed case category defaults to 1",
			code:     errors.ErrorCode("User.Input.Missing"),
			expected: 1,
			reason:   "case-sensitive category check",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.code.ExitCode(), tt.reason)
		})
	}
}

func TestErrorCodeConstants_UPGRADE_Category(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected string
	}{
		{
			name:     "ErrorCodeUserUpgradeVersionNotFound",
			code:     errors.ErrorCodeUserUpgradeVersionNotFound,
			expected: "USER.UPGRADE.VERSION_NOT_FOUND",
		},
		{
			name:     "ErrorCodeUserUpgradeAlreadyLatest",
			code:     errors.ErrorCodeUserUpgradeAlreadyLatest,
			expected: "USER.UPGRADE.ALREADY_LATEST",
		},
		{
			name:     "ErrorCodeSystemUpgradeChecksumMismatch",
			code:     errors.ErrorCodeSystemUpgradeChecksumMismatch,
			expected: "SYSTEM.UPGRADE.CHECKSUM_MISMATCH",
		},
		{
			name:     "ErrorCodeSystemUpgradeBinaryReplaceFailed",
			code:     errors.ErrorCodeSystemUpgradeBinaryReplaceFailed,
			expected: "SYSTEM.UPGRADE.BINARY_REPLACE_FAILED",
		},
		{
			name:     "ErrorCodeSystemUpgradeDownloadFailed",
			code:     errors.ErrorCodeSystemUpgradeDownloadFailed,
			expected: "SYSTEM.UPGRADE.DOWNLOAD_FAILED",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NotEmpty(t, string(tt.code))
			assert.Equal(t, tt.expected, string(tt.code))
		})
	}
}

func TestErrorCode_UPGRADE_Methods(t *testing.T) {
	tests := []struct {
		name           string
		code           errors.ErrorCode
		expectCategory string
		expectSubcat   string
		expectSpecific string
		expectValid    bool
		expectExitCode int
	}{
		{
			name:           "USER.UPGRADE.VERSION_NOT_FOUND",
			code:           errors.ErrorCodeUserUpgradeVersionNotFound,
			expectCategory: "USER",
			expectSubcat:   "UPGRADE",
			expectSpecific: "VERSION_NOT_FOUND",
			expectValid:    true,
			expectExitCode: 1,
		},
		{
			name:           "USER.UPGRADE.ALREADY_LATEST",
			code:           errors.ErrorCodeUserUpgradeAlreadyLatest,
			expectCategory: "USER",
			expectSubcat:   "UPGRADE",
			expectSpecific: "ALREADY_LATEST",
			expectValid:    true,
			expectExitCode: 1,
		},
		{
			name:           "SYSTEM.UPGRADE.CHECKSUM_MISMATCH",
			code:           errors.ErrorCodeSystemUpgradeChecksumMismatch,
			expectCategory: "SYSTEM",
			expectSubcat:   "UPGRADE",
			expectSpecific: "CHECKSUM_MISMATCH",
			expectValid:    true,
			expectExitCode: 4,
		},
		{
			name:           "SYSTEM.UPGRADE.BINARY_REPLACE_FAILED",
			code:           errors.ErrorCodeSystemUpgradeBinaryReplaceFailed,
			expectCategory: "SYSTEM",
			expectSubcat:   "UPGRADE",
			expectSpecific: "BINARY_REPLACE_FAILED",
			expectValid:    true,
			expectExitCode: 4,
		},
		{
			name:           "SYSTEM.UPGRADE.DOWNLOAD_FAILED",
			code:           errors.ErrorCodeSystemUpgradeDownloadFailed,
			expectCategory: "SYSTEM",
			expectSubcat:   "UPGRADE",
			expectSpecific: "DOWNLOAD_FAILED",
			expectValid:    true,
			expectExitCode: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expectCategory, tt.code.Category())
			assert.Equal(t, tt.expectSubcat, tt.code.Subcategory())
			assert.Equal(t, tt.expectSpecific, tt.code.Specific())
			assert.Equal(t, tt.expectValid, tt.code.IsValid())
			assert.Equal(t, tt.expectExitCode, tt.code.ExitCode())
		})
	}
}

func TestErrorCode_Taxonomy_Coverage(t *testing.T) {
	// Verify taxonomy covers all categories from spec
	categories := map[string][]errors.ErrorCode{
		"USER": {
			errors.ErrorCodeUserInputMissingFile,
			errors.ErrorCodeUserInputInvalidFormat,
			errors.ErrorCodeUserInputValidationFailed,
			errors.ErrorCodeUserUpgradeVersionNotFound,
			errors.ErrorCodeUserUpgradeAlreadyLatest,
		},
		"WORKFLOW": {
			errors.ErrorCodeWorkflowParseYAMLSyntax,
			errors.ErrorCodeWorkflowParseUnknownField,
			errors.ErrorCodeWorkflowValidationCycleDetected,
			errors.ErrorCodeWorkflowValidationMissingState,
			errors.ErrorCodeWorkflowValidationInvalidTransition,
		},
		"EXECUTION": {
			errors.ErrorCodeExecutionCommandFailed,
			errors.ErrorCodeExecutionCommandTimeout,
			errors.ErrorCodeExecutionParallelPartialFailure,
		},
		"SYSTEM": {
			errors.ErrorCodeSystemIOReadFailed,
			errors.ErrorCodeSystemIOWriteFailed,
			errors.ErrorCodeSystemIOPermissionDenied,
			errors.ErrorCodeSystemUpgradeChecksumMismatch,
			errors.ErrorCodeSystemUpgradeBinaryReplaceFailed,
			errors.ErrorCodeSystemUpgradeDownloadFailed,
		},
	}

	t.Run("all categories have codes", func(t *testing.T) {
		assert.Len(t, categories, 4, "should have exactly 4 categories")
		for category, codes := range categories {
			assert.NotEmpty(t, codes, "category %s should have at least one code", category)
		}
	})

	t.Run("all codes belong to correct category", func(t *testing.T) {
		for expectedCategory, codes := range categories {
			for _, code := range codes {
				assert.Equal(t, expectedCategory, code.Category(),
					"code %s should belong to category %s", code, expectedCategory)
			}
		}
	})
}

func TestErrorCodeExecutionPluginChecksumMismatch_Constant(t *testing.T) {
	assert.Equal(t, "EXECUTION.PLUGIN.CHECKSUM_MISMATCH", string(errors.ErrorCodeExecutionPluginChecksumMismatch))
}

func TestErrorCodeExecutionPluginChecksumMismatch_ExitCode(t *testing.T) {
	assert.Equal(t, 3, errors.ErrorCodeExecutionPluginChecksumMismatch.ExitCode())
}

func TestErrorCodeExecutionPluginChecksumMismatch_IsValid(t *testing.T) {
	code := errors.ErrorCodeExecutionPluginChecksumMismatch

	assert.True(t, code.IsValid())
	assert.Equal(t, "EXECUTION", code.Category())
	assert.Equal(t, "PLUGIN", code.Subcategory())
	assert.Equal(t, "CHECKSUM_MISMATCH", code.Specific())
}

func TestErrorCode_Taxonomy_Subcategories(t *testing.T) {
	// Verify expected subcategories exist
	subcategoryTests := []struct {
		category    string
		subcategory string
		codes       []errors.ErrorCode
	}{
		{
			category:    "USER",
			subcategory: "INPUT",
			codes: []errors.ErrorCode{
				errors.ErrorCodeUserInputMissingFile,
				errors.ErrorCodeUserInputInvalidFormat,
				errors.ErrorCodeUserInputValidationFailed,
			},
		},
		{
			category:    "USER",
			subcategory: "UPGRADE",
			codes: []errors.ErrorCode{
				errors.ErrorCodeUserUpgradeVersionNotFound,
				errors.ErrorCodeUserUpgradeAlreadyLatest,
			},
		},
		{
			category:    "WORKFLOW",
			subcategory: "PARSE",
			codes: []errors.ErrorCode{
				errors.ErrorCodeWorkflowParseYAMLSyntax,
				errors.ErrorCodeWorkflowParseUnknownField,
			},
		},
		{
			category:    "WORKFLOW",
			subcategory: "VALIDATION",
			codes: []errors.ErrorCode{
				errors.ErrorCodeWorkflowValidationCycleDetected,
				errors.ErrorCodeWorkflowValidationMissingState,
				errors.ErrorCodeWorkflowValidationInvalidTransition,
			},
		},
		{
			category:    "EXECUTION",
			subcategory: "COMMAND",
			codes: []errors.ErrorCode{
				errors.ErrorCodeExecutionCommandFailed,
				errors.ErrorCodeExecutionCommandTimeout,
			},
		},
		{
			category:    "EXECUTION",
			subcategory: "PARALLEL",
			codes: []errors.ErrorCode{
				errors.ErrorCodeExecutionParallelPartialFailure,
			},
		},
		{
			category:    "SYSTEM",
			subcategory: "IO",
			codes: []errors.ErrorCode{
				errors.ErrorCodeSystemIOReadFailed,
				errors.ErrorCodeSystemIOWriteFailed,
				errors.ErrorCodeSystemIOPermissionDenied,
			},
		},
		{
			category:    "SYSTEM",
			subcategory: "UPGRADE",
			codes: []errors.ErrorCode{
				errors.ErrorCodeSystemUpgradeChecksumMismatch,
				errors.ErrorCodeSystemUpgradeBinaryReplaceFailed,
				errors.ErrorCodeSystemUpgradeDownloadFailed,
			},
		},
	}

	for _, tt := range subcategoryTests {
		t.Run(tt.category+"."+tt.subcategory, func(t *testing.T) {
			for _, code := range tt.codes {
				assert.Equal(t, tt.category, code.Category(),
					"code %s should have category %s", code, tt.category)
				assert.Equal(t, tt.subcategory, code.Subcategory(),
					"code %s should have subcategory %s", code, tt.subcategory)
			}
		})
	}
}

// TestErrorCodeConstants_MCPProxy verifies all MCP_PROXY error codes exist with correct values.
// Relocated from internal/domain/ports/tool_provider_test.go (Mi11 cleanup).
func TestErrorCodeConstants_MCPProxy(t *testing.T) {
	tests := []struct {
		name     string
		code     errors.ErrorCode
		expected string
	}{
		{"UnknownKey", errors.ErrorCodeUserMCPProxyUnknownKey, "USER.MCP_PROXY.UNKNOWN_KEY"},
		{"UnknownPlugin", errors.ErrorCodeUserMCPProxyUnknownPlugin, "USER.MCP_PROXY.UNKNOWN_PLUGIN"},
		{"UnknownOperation", errors.ErrorCodeUserMCPProxyUnknownOperation, "USER.MCP_PROXY.UNKNOWN_OPERATION"},
		{"NameCollision", errors.ErrorCodeUserMCPProxyNameCollision, "USER.MCP_PROXY.NAME_COLLISION"},
		{"EmptyProxy", errors.ErrorCodeUserMCPProxyEmptyProxy, "USER.MCP_PROXY.EMPTY_PROXY"},
		{"UnsupportedProvider", errors.ErrorCodeUserMCPProxyUnsupportedProvider, "USER.MCP_PROXY.UNSUPPORTED_PROVIDER"},
		{"InfiniteLoopGuard", errors.ErrorCodeUserMCPProxyInfiniteLoopGuard, "USER.MCP_PROXY.INFINITE_LOOP_GUARD"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, string(tt.code), "error code value must match")
			assert.Equal(t, "USER", tt.code.Category(), "all MCP_PROXY codes must be USER category")
			assert.Equal(t, "MCP_PROXY", tt.code.Subcategory(), "all MCP_PROXY codes must have MCP_PROXY subcategory")
			assert.Equal(t, 1, tt.code.ExitCode(), "all MCP_PROXY codes must map to exit code 1")
			assert.True(t, tt.code.IsValid(), "all MCP_PROXY codes must be valid")
		})
	}
}

func TestErrorCode_USER_ACP_AreValid(t *testing.T) {
	tests := []struct {
		name string
		code errors.ErrorCode
	}{
		{
			name: "ErrorCodeUserACPInvalidPrompt is valid",
			code: errors.ErrorCodeUserACPInvalidPrompt,
		},
		{
			name: "ErrorCodeUserACPUnsupportedBlock is valid",
			code: errors.ErrorCodeUserACPUnsupportedBlock,
		},
		{
			name: "ErrorCodeUserACPPromptInFlight is valid",
			code: errors.ErrorCodeUserACPPromptInFlight,
		},
		{
			name: "ErrorCodeUserACPUnknownSession is valid",
			code: errors.ErrorCodeUserACPUnknownSession,
		},
		{
			name: "ErrorCodeUserACPProtocolVersionUnsupported is valid",
			code: errors.ErrorCodeUserACPProtocolVersionUnsupported,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.True(t, tt.code.IsValid())
		})
	}
}

func TestErrorCode_USER_ACP_Constants_Map_To_ExitOne(t *testing.T) {
	tests := []struct {
		name string
		code errors.ErrorCode
	}{
		{
			name: "ErrorCodeUserACPInvalidPrompt maps to exit code 1",
			code: errors.ErrorCodeUserACPInvalidPrompt,
		},
		{
			name: "ErrorCodeUserACPUnsupportedBlock maps to exit code 1",
			code: errors.ErrorCodeUserACPUnsupportedBlock,
		},
		{
			name: "ErrorCodeUserACPPromptInFlight maps to exit code 1",
			code: errors.ErrorCodeUserACPPromptInFlight,
		},
		{
			name: "ErrorCodeUserACPUnknownSession maps to exit code 1",
			code: errors.ErrorCodeUserACPUnknownSession,
		},
		{
			name: "ErrorCodeUserACPProtocolVersionUnsupported maps to exit code 1",
			code: errors.ErrorCodeUserACPProtocolVersionUnsupported,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, 1, tt.code.ExitCode())
		})
	}
}

func TestErrorCode_USER_ACP_Parsing(t *testing.T) {
	tests := []struct {
		name             string
		code             errors.ErrorCode
		expectedCat      string
		expectedSubcat   string
		expectedSpecific string
	}{
		{
			name:             "ErrorCodeUserACPInvalidPrompt parses correctly",
			code:             errors.ErrorCodeUserACPInvalidPrompt,
			expectedCat:      "USER",
			expectedSubcat:   "ACP",
			expectedSpecific: "INVALID_PROMPT",
		},
		{
			name:             "ErrorCodeUserACPUnsupportedBlock parses correctly",
			code:             errors.ErrorCodeUserACPUnsupportedBlock,
			expectedCat:      "USER",
			expectedSubcat:   "ACP",
			expectedSpecific: "UNSUPPORTED_BLOCK",
		},
		{
			name:             "ErrorCodeUserACPPromptInFlight parses correctly",
			code:             errors.ErrorCodeUserACPPromptInFlight,
			expectedCat:      "USER",
			expectedSubcat:   "ACP",
			expectedSpecific: "PROMPT_IN_FLIGHT",
		},
		{
			name:             "ErrorCodeUserACPUnknownSession parses correctly",
			code:             errors.ErrorCodeUserACPUnknownSession,
			expectedCat:      "USER",
			expectedSubcat:   "ACP",
			expectedSpecific: "UNKNOWN_SESSION",
		},
		{
			name:             "ErrorCodeUserACPProtocolVersionUnsupported parses correctly",
			code:             errors.ErrorCodeUserACPProtocolVersionUnsupported,
			expectedCat:      "USER",
			expectedSubcat:   "ACP",
			expectedSpecific: "PROTOCOL_VERSION_UNSUPPORTED",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expectedCat, tt.code.Category())
			assert.Equal(t, tt.expectedSubcat, tt.code.Subcategory())
			assert.Equal(t, tt.expectedSpecific, tt.code.Specific())
		})
	}
}

func TestDelegationErrorCodesAreStable(t *testing.T) {
	tests := []struct {
		name string
		code errors.ErrorCode
		want string
	}{
		{name: "invalid request", code: errors.ErrorCodeExecutionPluginDelegationInvalidRequest, want: "EXECUTION.PLUGIN.DELEGATION_INVALID_REQUEST"},
		{name: "scope invalid", code: errors.ErrorCodeExecutionPluginDelegationScopeInvalid, want: "EXECUTION.PLUGIN.DELEGATION_SCOPE_INVALID"},
		{name: "target missing", code: errors.ErrorCodeExecutionPluginDelegationTargetMissing, want: "EXECUTION.PLUGIN.DELEGATION_TARGET_MISSING"},
		{name: "operation unknown", code: errors.ErrorCodeExecutionPluginDelegationOperationUnknown, want: "EXECUTION.PLUGIN.DELEGATION_OPERATION_UNKNOWN"},
		{name: "denied", code: errors.ErrorCodeExecutionPluginDelegationDenied, want: "EXECUTION.PLUGIN.DELEGATION_DENIED"},
		{name: "cycle", code: errors.ErrorCodeExecutionPluginDelegationCycle, want: "EXECUTION.PLUGIN.DELEGATION_CYCLE"},
		{name: "canceled", code: errors.ErrorCodeExecutionPluginDelegationCanceled, want: "EXECUTION.PLUGIN.DELEGATION_CANCELED"},
		{name: "deadline exceeded", code: errors.ErrorCodeExecutionPluginDelegationDeadlineExceeded, want: "EXECUTION.PLUGIN.DELEGATION_DEADLINE_EXCEEDED"},
		{name: "target unavailable", code: errors.ErrorCodeExecutionPluginDelegationTargetUnavailable, want: "EXECUTION.PLUGIN.DELEGATION_TARGET_UNAVAILABLE"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, string(tt.code))
			assert.Equal(t, "EXECUTION", tt.code.Category())
			assert.True(t, tt.code.IsValid())
			assert.Equal(t, 3, tt.code.ExitCode())
		})
	}

	assert.Equal(t, "EXECUTION.PLUGIN.DISABLED", string(errors.ErrorCodeExecutionPluginDisabled))
}

func TestSchemaErrorCodesPreserveExitTaxonomy(t *testing.T) {
	current := mustSchemaReference(t, "1.0.0")
	target := mustSchemaReference(t, "2.0.0")
	revision := schema.NewRevision([]byte("workflow source"))
	cleanedPath := filepath.Clean("/workspace/./workflow.yaml")

	t.Run("interpreter boundary preserves exact inputs and diagnostics", func(t *testing.T) {
		artifact, artifactErr := schema.NewArtifact(current, "0.13.1", []byte(`{"type":"object"}`))
		require.NoError(t, artifactErr)

		path := filepath.Clean("/workspace/workflow.yaml")
		source := []byte("schema:\n  version: 1.0.0\n")
		decodedWorkflow := &workflow.Workflow{Name: "decoded"}
		diagnostics := []schema.Diagnostic{
			{
				Path: "schema.version", Severity: schema.SeverityWarning,
				Code: schema.DiagnosticCode("schema_deprecated"), Message: "schema is deprecated",
				ManualAction: "migrate to 2.0.0",
			},
			{
				Path: "states.deploy.operation", Severity: schema.SeverityError,
				Code: schema.DiagnosticCode("schema_operation_invalid"), Message: "operation is not available",
				ManualAction: "select an available operation",
			},
		}

		interpreterCalls := 0
		interpreter := workflowSchemaInterpreterFake(func(
			_ context.Context,
			gotArtifact schema.Artifact,
			gotPath string,
			gotSource []byte,
		) (*workflow.Workflow, []schema.Diagnostic, error) {
			interpreterCalls++
			assert.Equal(t, artifact, gotArtifact)
			assert.Equal(t, path, gotPath)
			assert.Equal(t, source, gotSource)
			return decodedWorkflow, diagnostics, nil
		})

		semanticCalls := 0
		decoded, gotDiagnostics, err := interpretBeforeSemanticValidation(
			context.Background(), interpreter, artifact, path, source,
			func(*workflow.Workflow) { semanticCalls++ },
		)

		require.NoError(t, err)
		assert.Same(t, decodedWorkflow, decoded)
		assert.Equal(t, diagnostics, gotDiagnostics)
		assert.Equal(t, 1, interpreterCalls)
		assert.Zero(t, semanticCalls, "artifact-invalid workflows must not reach semantic validation")
	})

	for _, failure := range []struct {
		name string
		err  error
	}{
		{name: "parser failure", err: stderrors.New("parse artifact")},
		{name: "adapter failure", err: stderrors.New("decode workflow")},
	} {
		t.Run(failure.name+" remains an error", func(t *testing.T) {
			interpreter := workflowSchemaInterpreterFake(func(
				context.Context,
				schema.Artifact,
				string,
				[]byte,
			) (*workflow.Workflow, []schema.Diagnostic, error) {
				return nil, nil, failure.err
			})

			semanticCalls := 0
			_, _, err := interpretBeforeSemanticValidation(
				context.Background(), interpreter, schema.Artifact{}, "workflow.yaml", nil,
				func(*workflow.Workflow) { semanticCalls++ },
			)

			require.ErrorIs(t, err, failure.err)
			assert.Zero(t, semanticCalls)
		})
	}

	invalidReference := &schema.InvalidReferenceError{ID: schema.WorkflowSchemaID, Version: "latest", Reason: "version must be exact"}
	unsupportedVersion := &schema.UnsupportedVersionError{Reference: target, Supported: []schema.Reference{current}}
	ambiguousVersion := &schema.AmbiguousVersionError{Candidates: []schema.Reference{current, target}}
	migrationUnavailable := &schema.MigrationUnavailableError{Source: current, Target: target}
	manualResolution := &schema.ManualResolutionError{Diagnostic: schema.Diagnostic{
		Path: "states.deploy.operation", Severity: schema.SeverityError,
		Code: schema.DiagnosticCode("schema_manual_resolution_required"),
	}}
	pluginMetadataMissing := &schemaTaxonomyCause{kind: "plugin metadata missing"}
	pluginMetadataInvalid := &schemaTaxonomyCause{kind: "plugin metadata invalid"}
	pluginMetadataIncompatible := &schemaTaxonomyCause{kind: "plugin metadata incompatible"}
	staleRevision := &schema.StaleRevisionError{Expected: revision, Actual: schema.NewRevision([]byte("changed source"))}
	invalidTargetSchema := &workflow.ValidationError{
		Level: workflow.ValidationLevelError, Code: workflow.ErrSchemaUnsupportedVersion,
		Path: "schema.version", Message: "migrated draft does not match the target schema",
	}
	readFailure := &os.PathError{Op: "open", Path: cleanedPath, Err: os.ErrNotExist}
	writeFailure := &os.PathError{Op: "write", Path: cleanedPath, Err: os.ErrInvalid}
	permissionFailure := &os.PathError{Op: "open", Path: cleanedPath, Err: os.ErrPermission}

	tests := []struct {
		name     string
		code     errors.ErrorCode
		wantCode string
		exitCode int
		details  map[string]any
		cause    error
		asTarget func() any
	}{
		{
			name: "invalid_reference", code: errors.ErrorCodeUserSchemaInvalidReference,
			wantCode: "USER.SCHEMA.INVALID_REFERENCE", exitCode: 1,
			details: map[string]any{"schema_id": schema.WorkflowSchemaID, "schema_version": "latest"},
			cause:   invalidReference, asTarget: func() any { return new(*schema.InvalidReferenceError) },
		},
		{
			name: "unsupported_version", code: errors.ErrorCodeUserSchemaUnsupportedVersion,
			wantCode: "USER.SCHEMA.UNSUPPORTED_VERSION", exitCode: 1,
			details: map[string]any{"schema_id": schema.WorkflowSchemaID, "schema_version": target.Version.String()},
			cause:   unsupportedVersion, asTarget: func() any { return new(*schema.UnsupportedVersionError) },
		},
		{
			name: "ambiguous_version", code: errors.ErrorCodeUserSchemaAmbiguousVersion,
			wantCode: "USER.SCHEMA.AMBIGUOUS_VERSION", exitCode: 1,
			details: map[string]any{"schema_id": schema.WorkflowSchemaID},
			cause:   ambiguousVersion, asTarget: func() any { return new(*schema.AmbiguousVersionError) },
		},
		{
			name: "migration_unavailable", code: errors.ErrorCodeUserSchemaMigrationUnavailable,
			wantCode: "USER.SCHEMA.MIGRATION_UNAVAILABLE", exitCode: 1,
			details: map[string]any{"schema_id": schema.WorkflowSchemaID, "schema_version": target.Version.String()},
			cause:   migrationUnavailable, asTarget: func() any { return new(*schema.MigrationUnavailableError) },
		},
		{
			name: "manual_resolution", code: errors.ErrorCodeUserSchemaManualResolutionRequired,
			wantCode: "USER.SCHEMA.MANUAL_RESOLUTION_REQUIRED", exitCode: 1,
			details: map[string]any{"diagnostic_code": "schema_manual_resolution_required", "diagnostic_path": "states.deploy.operation"},
			cause:   manualResolution, asTarget: func() any { return new(*schema.ManualResolutionError) },
		},
		{
			name: "plugin_metadata_missing", code: errors.ErrorCodeUserSchemaPluginMetadataMissing,
			wantCode: "USER.SCHEMA.PLUGIN_METADATA_MISSING", exitCode: 1,
			details: map[string]any{"plugin": "release"},
			cause:   pluginMetadataMissing, asTarget: func() any { return new(*schemaTaxonomyCause) },
		},
		{
			name: "plugin_metadata_invalid", code: errors.ErrorCodeUserSchemaPluginMetadataInvalid,
			wantCode: "USER.SCHEMA.PLUGIN_METADATA_INVALID", exitCode: 1,
			details: map[string]any{"plugin": "release"},
			cause:   pluginMetadataInvalid, asTarget: func() any { return new(*schemaTaxonomyCause) },
		},
		{
			name: "plugin_metadata_incompatible", code: errors.ErrorCodeUserSchemaPluginMetadataIncompatible,
			wantCode: "USER.SCHEMA.PLUGIN_METADATA_INCOMPATIBLE", exitCode: 1,
			details: map[string]any{"plugin": "release", "schema_version": target.Version.String()},
			cause:   pluginMetadataIncompatible, asTarget: func() any { return new(*schemaTaxonomyCause) },
		},
		{
			name: "stale_revision", code: errors.ErrorCodeUserSchemaStaleRevision,
			wantCode: "USER.SCHEMA.STALE_REVISION", exitCode: 1,
			details: map[string]any{"path": cleanedPath, "revision": string(revision), "operation": "compare_and_save"},
			cause:   staleRevision, asTarget: func() any { return new(*schema.StaleRevisionError) },
		},
		{
			name: "invalid_target_schema", code: errors.ErrorCodeWorkflowValidationInvalidSchema,
			wantCode: "WORKFLOW.VALIDATION.INVALID_SCHEMA", exitCode: 2,
			details: map[string]any{"diagnostic_code": string(workflow.ErrSchemaUnsupportedVersion), "diagnostic_path": "schema.version"},
			cause:   invalidTargetSchema, asTarget: func() any { return new(*workflow.ValidationError) },
		},
		{
			name: "io_read", code: errors.ErrorCodeSystemIOReadFailed,
			wantCode: "SYSTEM.IO.READ_FAILED", exitCode: 4,
			details: map[string]any{"path": cleanedPath, "operation": "open"},
			cause:   readFailure, asTarget: func() any { return new(*os.PathError) },
		},
		{
			name: "io_write", code: errors.ErrorCodeSystemIOWriteFailed,
			wantCode: "SYSTEM.IO.WRITE_FAILED", exitCode: 4,
			details: map[string]any{"path": cleanedPath, "operation": "write"},
			cause:   writeFailure, asTarget: func() any { return new(*os.PathError) },
		},
		{
			name: "io_permission", code: errors.ErrorCodeSystemIOPermissionDenied,
			wantCode: "SYSTEM.IO.PERMISSION_DENIED", exitCode: 4,
			details: map[string]any{"path": cleanedPath, "operation": "open"},
			cause:   permissionFailure, asTarget: func() any { return new(*os.PathError) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			structured := errors.NewStructuredError(tt.code, tt.name, tt.details, tt.cause)

			assert.Equal(t, tt.code, structured.Code)
			assert.Equal(t, tt.wantCode, string(structured.Code))
			assert.Equal(t, tt.exitCode, structured.ExitCode())
			assert.Equal(t, tt.details, structured.Details)
			for _, forbidden := range []string{"raw", "source", "bytes", "draft", "diff", "defaults", "examples", "plugin_configuration"} {
				assert.NotContains(t, structured.Details, forbidden)
			}
			assert.True(t, stderrors.Is(structured, tt.cause))

			target := tt.asTarget()
			require.True(t, stderrors.As(structured, target))
			actual := reflect.ValueOf(target).Elem().Interface().(error)
			assert.Same(t, tt.cause, actual)
		})
	}
}

func mustSchemaReference(t *testing.T, version string) schema.Reference {
	t.Helper()

	reference, err := schema.ParseReference(schema.WorkflowSchemaID, version)
	require.NoError(t, err)
	return reference
}
