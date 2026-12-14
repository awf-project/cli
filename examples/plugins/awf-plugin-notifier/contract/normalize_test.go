package notifier

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNotifierNormalizationAppliesDefaultsAndOverrides(t *testing.T) {
	tests := []struct {
		name      string
		operation string
		inputs    map[string]any
		defaults  Defaults
		want      NormalizedRequest
	}{
		{
			name: "send_with_defaults", operation: OperationSend,
			inputs:   map[string]any{"text": "hello", "rich": map[string]any{"kind": "card"}, "thread_id": "thread-1"},
			defaults: Defaults{Backend: "recording", Channel: "alerts"},
			want:     NormalizedRequest{QualifiedOperation: "recording.send", Inputs: map[string]any{"channel": "alerts", "text": "hello", "rich": map[string]any{"kind": "card"}, "thread_id": "thread-1"}},
		},
		{
			name: "update_with_explicit_routing", operation: OperationUpdate,
			inputs:   map[string]any{"backend": "slack", "channel": "deploys", "message_id": "message-1", "text": "updated"},
			defaults: Defaults{Backend: "recording", Channel: "alerts"},
			want:     NormalizedRequest{QualifiedOperation: "slack.update", Inputs: map[string]any{"channel": "deploys", "message_id": "message-1", "text": "updated"}},
		},
		{
			name: "react", operation: OperationReact,
			inputs: map[string]any{"backend": "recording", "channel": "alerts", "message_id": "message-1", "emoji": ":white_check_mark:", "extension": true},
			want:   NormalizedRequest{QualifiedOperation: "recording.react", Inputs: map[string]any{"channel": "alerts", "message_id": "message-1", "emoji": ":white_check_mark:", "extension": true}},
		},
		{
			name: "upload", operation: OperationUpload,
			inputs:   map[string]any{"filename": "report.txt", "content": "report", "title": "Report"},
			defaults: Defaults{Backend: "recording", Channel: "files"},
			want:     NormalizedRequest{QualifiedOperation: "recording.upload", Inputs: map[string]any{"channel": "files", "filename": "report.txt", "content": "report", "title": "Report"}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before := cloneTestInputs(test.inputs)
			got, err := Normalize(test.operation, test.inputs, test.defaults)

			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			assert.Equal(t, before, test.inputs)
			require.NotNil(t, got.Inputs)
			got.Inputs["clone_probe"] = true
			_, callerHasProbe := test.inputs["clone_probe"]
			assert.False(t, callerHasProbe)
			_, hasBackend := got.Inputs["backend"]
			assert.False(t, hasBackend)
			_, hasChannel := got.Inputs["channel"]
			assert.True(t, hasChannel)
		})
	}
}

func TestNotifierNormalizationRejectsInvalidInputs(t *testing.T) {
	validDefaults := Defaults{Backend: "recording", Channel: "alerts"}
	tests := []struct {
		name      string
		operation string
		inputs    map[string]any
		defaults  Defaults
		want      string
	}{
		{"unknown_operation", "notifier.unknown", map[string]any{"text": "hello"}, validDefaults, `notifier: invalid input: operation: unknown operation "notifier.unknown"`},
		{"missing_backend", OperationSend, map[string]any{"text": "hello"}, Defaults{Channel: "alerts"}, "notifier: invalid input: backend: is required"},
		{"blank_backend", OperationSend, map[string]any{"backend": " ", "text": "hello"}, validDefaults, "notifier: invalid input: backend: must not be blank"},
		{"wrong_type_backend", OperationSend, map[string]any{"backend": 7, "text": "hello"}, validDefaults, "notifier: invalid input: backend: must be a string"},
		{"null_backend", OperationSend, map[string]any{"backend": nil, "text": "hello"}, validDefaults, "notifier: invalid input: backend: must be a string"},
		{"dotted_backend", OperationSend, map[string]any{"backend": "bad.backend", "text": "hello"}, validDefaults, "notifier: invalid input: backend: must not contain dots"},
		{"reserved_backend", OperationSend, map[string]any{"backend": "notifier", "text": "hello"}, validDefaults, "notifier: invalid input: backend: is reserved"},
		{"missing_channel", OperationSend, map[string]any{"text": "hello"}, Defaults{Backend: "recording"}, "notifier: invalid input: channel: is required"},
		{"blank_channel", OperationSend, map[string]any{"channel": " ", "text": "hello"}, validDefaults, "notifier: invalid input: channel: must not be blank"},
		{"wrong_type_channel", OperationSend, map[string]any{"channel": 7, "text": "hello"}, validDefaults, "notifier: invalid input: channel: must be a string"},
		{"null_channel", OperationSend, map[string]any{"channel": nil, "text": "hello"}, validDefaults, "notifier: invalid input: channel: must be a string"},
		{"missing_text", OperationSend, map[string]any{}, validDefaults, "notifier: invalid input: text: is required"},
		{"blank_text", OperationSend, map[string]any{"text": " "}, validDefaults, "notifier: invalid input: text: must not be blank"},
		{"wrong_type_text", OperationSend, map[string]any{"text": 7}, validDefaults, "notifier: invalid input: text: must be a string"},
		{"null_text", OperationSend, map[string]any{"text": nil}, validDefaults, "notifier: invalid input: text: must be a string"},
		{"missing_update_message_id", OperationUpdate, map[string]any{"text": "updated"}, validDefaults, "notifier: invalid input: message_id: is required"},
		{"missing_update_text", OperationUpdate, map[string]any{"message_id": "message-1"}, validDefaults, "notifier: invalid input: text: is required"},
		{"missing_react_message_id", OperationReact, map[string]any{"emoji": ":wave:"}, validDefaults, "notifier: invalid input: message_id: is required"},
		{"missing_react_emoji", OperationReact, map[string]any{"message_id": "message-1"}, validDefaults, "notifier: invalid input: emoji: is required"},
		{"missing_upload_filename", OperationUpload, map[string]any{"content": "report"}, validDefaults, "notifier: invalid input: filename: is required"},
		{"missing_upload_content", OperationUpload, map[string]any{"filename": "report.txt"}, validDefaults, "notifier: invalid input: content: is required"},
		{"blank_optional_thread_id", OperationSend, map[string]any{"text": "hello", "thread_id": " "}, validDefaults, "notifier: invalid input: thread_id: must not be blank"},
		{"wrong_type_optional_thread_id", OperationSend, map[string]any{"text": "hello", "thread_id": 7}, validDefaults, "notifier: invalid input: thread_id: must be a string"},
		{"null_optional_title", OperationUpload, map[string]any{"filename": "report.txt", "content": "report", "title": nil}, validDefaults, "notifier: invalid input: title: must be a string"},
		{"non_object_rich", OperationSend, map[string]any{"text": "hello", "rich": "{}"}, validDefaults, "notifier: invalid input: rich: must be an object"},
		{"null_rich", OperationSend, map[string]any{"text": "hello", "rich": nil}, validDefaults, "notifier: invalid input: rich: must be an object"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before := cloneTestInputs(test.inputs)
			got, err := Normalize(test.operation, test.inputs, test.defaults)

			require.Error(t, err)
			assert.Equal(t, NormalizedRequest{}, got)
			assert.True(t, errors.Is(err, ErrInvalidInput))
			assert.EqualError(t, err, test.want)
			assert.Equal(t, before, test.inputs)
		})
	}
}

func cloneTestInputs(inputs map[string]any) map[string]any {
	clone := make(map[string]any, len(inputs))
	for key, value := range inputs {
		if nested, ok := value.(map[string]any); ok {
			nestedClone := make(map[string]any, len(nested))
			for nestedKey, nestedValue := range nested {
				nestedClone[nestedKey] = nestedValue
			}
			clone[key] = nestedClone
			continue
		}
		clone[key] = value
	}
	return clone
}
