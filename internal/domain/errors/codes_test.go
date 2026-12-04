package errors_test

import (
	"testing"

	"github.com/awf-project/cli/internal/domain/errors"
	"github.com/stretchr/testify/assert"
)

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
