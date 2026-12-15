package main

import (
	"context"
	"fmt"
	"testing"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/require"
)

type delegateFunc func(context.Context, string, map[string]any) (*sdk.OperationResult, error)

func (f delegateFunc) DelegateOperation(ctx context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
	return f(ctx, name, inputs)
}

func TestTrackerCreateIssueUsesOverrideAndFiltersResults(t *testing.T) {
	plugin := trackerPlugin{
		defaultBackend: "jira",
		host: delegateFunc(func(_ context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
			require.Equal(t, "tracker-linear.create_issue", name)
			require.Equal(t, map[string]any{"title": "Release blocker"}, inputs)
			return sdk.NewSuccessResult("created", map[string]any{
				"id": "123", "key": "TEST-27", "url": "https://tracker.invalid/TEST-27",
				"adapter_only": "private fixture detail",
			}), nil
		}),
	}

	result, err := plugin.HandleOperation(t.Context(), "create_issue", map[string]any{
		"backend": "linear", "title": "Release blocker",
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Success)
	require.Equal(t, "TEST-27", result.Data["key"])
	require.NotContains(t, result.Data, "adapter_only")
}

func TestTrackerDelegationErrors(t *testing.T) {
	tests := []struct {
		name      string
		delegate  error
		want      string
		wantCause error
	}{
		{
			name:     "missing adapter",
			delegate: &sdk.DelegationError{Code: sdk.DelegationErrorCodeTargetMissing},
			want:     "tracker adapter unavailable for tracker-jira.get_issue",
		},
		{
			name:     "disabled adapter",
			delegate: &sdk.DelegationError{Code: sdk.DelegationErrorCodeDisabled},
			want:     "tracker adapter unavailable for tracker-jira.get_issue",
		},
		{
			name:     "unavailable adapter",
			delegate: &sdk.DelegationError{Code: sdk.DelegationErrorCodeTargetUnavailable},
			want:     "tracker adapter unavailable for tracker-jira.get_issue",
		},
		{
			name:     "missing operation",
			delegate: &sdk.DelegationError{Code: sdk.DelegationErrorCodeOperationUnknown},
			want:     "tracker adapter does not expose tracker-jira.get_issue",
		},
		{
			name:     "private adapter error",
			delegate: fmt.Errorf("private fixture detail"),
			want:     "tracker adapter execution failed",
		},
		{
			name:      "cancellation",
			delegate:  fmt.Errorf("delegation stopped: %w", context.Canceled),
			wantCause: context.Canceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := trackerPlugin{
				defaultBackend: "jira",
				host: delegateFunc(func(context.Context, string, map[string]any) (*sdk.OperationResult, error) {
					return nil, tt.delegate
				}),
			}
			result, err := plugin.HandleOperation(t.Context(), "get_issue", map[string]any{"key": "TEST-27"})
			if tt.wantCause != nil {
				require.ErrorIs(t, err, tt.wantCause)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.False(t, result.Success)
			require.Equal(t, tt.want, result.Error)
		})
	}
}
