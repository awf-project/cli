// Package http implements AWF's built-in HTTP request operation.
//
// Workflow steps can make declarative requests to HTTP APIs through
// http.request and reference the response in subsequent steps.
//
// # Architecture Role
//
// HTTPOperationProvider implements the domain port ports.OperationProvider.
// The execution service uses that port to discover and run operations. The
// plugin uses the shared pluginmodel schema and result types and delegates
// request handling to AWF's shared httpx.Client.
//
// # Declarative Operation (operations.go)
//
// AllOperations defines the schema for http.request. It accepts:
//
//   - url (required): Target URL using http:// or https://.
//   - method (required): GET, POST, PUT, or DELETE, case-insensitive.
//   - headers (optional): Request headers as key-value pairs.
//   - body (optional): Raw request body. The caller handles JSON encoding.
//   - timeout (optional): Positive request timeout in seconds.
//   - retryable_status_codes (optional): HTTP status codes to treat as failures,
//     for example 429, 502, or 503.
//
// The response outputs are status_code, body, headers, and body_truncated.
// A later step can reference a value such as
// {{states.step_name.Response.status_code}}.
//
// # Provider Implementation (provider.go)
//
// The provider builds its operation registry from AllOperations. ListOperations
// and GetOperation expose the schema. Execute dispatches http.request to the
// handler, which validates the inputs, normalizes the method, calls the shared
// HTTP client, and converts its response into workflow outputs.
//
// # Error Handling
//
// Invalid required inputs, invalid timeout values, and transport failures
// produce failed operation results. Context cancellation and deadline expiry
// are returned as Go errors that preserve the underlying context error.
//
// A received HTTP response produces a successful result unless its status
// appears in retryable_status_codes. A matching status produces a failed result
// while preserving the response outputs. The workflow retry policy controls
// subsequent attempts.
//
// # Integration Points
//
// The CLI's validation provider in internal/interfaces/cli exposes the HTTP
// schema when the built-in plugin is enabled. During execution, the setup in
// internal/application creates an httpx.Client with the configured options and
// adds the HTTP provider to the composite operation provider.
//
// # Request Limits and Validation
//
// The provider requires an HTTP or HTTPS URL and propagates context cancellation
// to the client. An explicit timeout sets a request deadline bounded by any
// earlier deadline on the parent context. With no timeout input, the operation
// adds no deadline of its own.
//
// The provider captures up to 1 MiB of the response body and sets
// body_truncated when the response exceeds that limit.
package http
