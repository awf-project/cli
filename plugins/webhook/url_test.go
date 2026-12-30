package webhook

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildWorkflowRunURL(t *testing.T) {
	const base = "https://hooks.example"
	for _, tc := range []struct {
		name, base, scope, workflow, want string
	}{
		{"local", "http://localhost:8080", "local", "deploy", "http://localhost:8080/api/workflows/local/deploy/run"},
		{"root slash", base + "/", "ops", "deploy", base + "/api/workflows/ops/deploy/run"},
		{"proxy prefix", base + "/edge/v1", "ops", "deploy", base + "/edge/v1/api/workflows/ops/deploy/run"},
		{"escaped segments", base + "/edge/v1/", "my pack", "build #1", base + "/edge/v1/api/workflows/my%20pack/build%20%231/run"},
		{"relative", "/proxy", "local", "deploy", ""},
		{"missing host", "https:///proxy", "local", "deploy", ""},
		{"unsupported scheme", "ftp://hooks.example", "local", "deploy", ""},
		{"credentials", "https://user:pass@hooks.example", "local", "deploy", ""},
		{"query", base + "?q=x", "local", "deploy", ""},
		{"fragment", base + "#part", "local", "deploy", ""},
		{"prefix traversal", base + "/../edge", "local", "deploy", ""},
		{"encoded prefix traversal", base + "/%2e%2E/edge", "local", "deploy", ""},
		{"encoded prefix separator", base + "/edge%2Fmore", "local", "deploy", ""},
		{"empty scope", base, "", "deploy", ""},
		{"empty workflow", base, "local", "", ""},
		{"dot", base, ".", "deploy", ""},
		{"parent", base, "local", "..", ""},
		{"slash", base, "ops/team", "deploy", ""},
		{"backslash", base, "local", "a\\b", ""},
		{"encoded traversal", base, "%2e%2e", "deploy", ""},
		{"encoded slash", base, "local", "a%2fb", ""},
		{"encoded backslash", base, "a%5Cb", "deploy", ""},
		{"nested encoding", base, "local", "a%252fb", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := buildWorkflowRunURL(tc.base, tc.scope, tc.workflow)
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
