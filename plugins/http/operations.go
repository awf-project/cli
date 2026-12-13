package http

import "github.com/awf-project/cli/internal/domain/pluginmodel"

func AllOperations() []pluginmodel.OperationSchema {
	return []pluginmodel.OperationSchema{
		{
			Name:        "http.request",
			PluginName:  "http",
			Description: "Perform HTTP request (GET, POST, PUT, DELETE) with configurable timeout and headers",
			Inputs: map[string]pluginmodel.InputSchema{
				"url": {
					Type:        pluginmodel.InputTypeString,
					Required:    true,
					Description: "Target URL (must start with http:// or https://)",
					Validation:  "url",
				},
				"method": {
					Type:        pluginmodel.InputTypeString,
					Required:    true,
					Description: "HTTP method: GET, POST, PUT, DELETE (case-insensitive)",
				},
				"headers": {
					Type:        pluginmodel.InputTypeObject,
					Description: "HTTP headers (key-value pairs)",
				},
				"body": {
					Type:        pluginmodel.InputTypeString,
					Description: "Request body (raw string, JSON encoding is caller's responsibility)",
				},
				"timeout": {
					Type:        pluginmodel.InputTypeInteger,
					Description: "Optional request timeout in seconds (must be positive when provided)",
				},
				"retryable_status_codes": {
					Type:        pluginmodel.InputTypeArray,
					Description: "HTTP status codes that should be treated as retryable failures (e.g., [429, 502, 503])",
				},
			},
			Outputs: []string{"status_code", "body", "headers", "body_truncated"},
		},
	}
}
