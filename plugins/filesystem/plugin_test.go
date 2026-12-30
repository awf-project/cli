package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"

	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const privateMarker = "https://private.example/object?signature=secret"

type filesystemRecorder struct {
	calls     int
	ctx       context.Context
	operation string
	inputs    map[string]any
	result    *sdk.OperationResult
	err       error
}

func (r *filesystemRecorder) DelegateOperation(ctx context.Context, operation string, inputs map[string]any) (*sdk.OperationResult, error) {
	r.calls++
	r.ctx, r.operation, r.inputs = ctx, operation, inputs
	return r.result, r.err
}

func TestFilesystemSchemasAndDefaults(t *testing.T) {
	p := NewFilesystemPlugin()
	require.Equal(t, "filesystem", p.Name())
	require.Equal(t, "1.0.0", p.Version())
	require.Equal(t, []string{"write", "read", "delete", "list", "presign", "copy"}, p.Operations())
	locator := []sdk.InputMeta{{Name: "backend", Type: "string"}, {Name: "uri", Type: "string"}, {Name: "path", Type: "string"}}
	metadata := sdk.InputMeta{Name: "metadata", Type: "object"}
	size := sdk.OutputMeta{Name: "size", Type: "integer"}
	okField := sdk.OutputMeta{Name: "ok", Type: "boolean"}
	for _, tc := range []struct {
		verb    string
		inputs  []sdk.InputMeta
		outputs []sdk.OutputMeta
	}{
		{
			"write",
			append(locator, sdk.InputMeta{Name: "content", Type: "string"}, sdk.InputMeta{Name: "source", Type: "string"}, sdk.InputMeta{Name: "content_type", Type: "string"}, metadata),
			[]sdk.OutputMeta{{Name: "uri", Type: "string"}, size, {Name: "etag", Type: "string"}},
		},
		{
			"read",
			append(locator, sdk.InputMeta{Name: "destination", Type: "string"}, sdk.InputMeta{Name: "max_bytes", Type: "integer"}),
			[]sdk.OutputMeta{size, {Name: "content", Type: "string"}, {Name: "path", Type: "string"}},
		},
		{"delete", locator, []sdk.OutputMeta{okField}},
		{
			"list",
			append(locator, sdk.InputMeta{Name: "prefix", Type: "string"}, sdk.InputMeta{Name: "max_keys", Type: "integer"}),
			[]sdk.OutputMeta{{Name: "entries", Type: "array"}},
		},
		{
			"presign",
			append(locator, sdk.InputMeta{Name: "expires", Type: "integer"}),
			[]sdk.OutputMeta{{Name: "url", Type: "string"}, {Name: "expires_at", Type: "string"}},
		},
		{
			"copy",
			[]sdk.InputMeta{{Name: "source_uri", Type: "string", Required: true}, {Name: "destination_uri", Type: "string", Required: true}, metadata},
			[]sdk.OutputMeta{okField, {Name: "destination_uri", Type: "string"}},
		},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			schema, found := p.GetOperationSchema(tc.verb)
			require.True(t, found)
			assert.True(t, schema.MetadataAvailable)
			assert.NotEmpty(t, strings.TrimSpace(schema.Description))
			assert.Equal(t, tc.inputs, schema.Inputs)
			assert.Equal(t, tc.outputs, schema.Outputs)
		})
	}
	schema, found := p.GetOperationSchema("filesystem.read")
	assert.False(t, found)
	assert.Equal(t, sdk.OperationMeta{}, schema)

	t.Run("replace and preserve defaults", func(t *testing.T) {
		ctx := t.Context()
		host := &filesystemRecorder{result: sdk.NewSuccessResult("", map[string]any{"ok": true})}
		p.host = host
		checkDelete := func(operation, path string) {
			t.Helper()
			_, err := p.HandleOperation(ctx, "delete", map[string]any{"path": "bucket/key"})
			require.NoError(t, err)
			require.Equal(t, operation, host.operation)
			require.Equal(t, map[string]any{"path": path}, host.inputs)
		}
		require.NoError(t, p.Init(ctx, map[string]any{"backend": "s3"}))
		checkDelete("filesystem-s3.delete", "bucket/key")
		require.NoError(t, p.Init(ctx, map[string]any{"backend": "local", "root": "/data"}))
		for _, config := range []map[string]any{nil, {"backend": 12}, {"backend": privateMarker}, {"backend": "azure", "root": 12}, {"backend": "gcs", "root": "  "}} {
			err := p.Init(ctx, config)
			require.ErrorIs(t, err, sdk.ErrInvalidInput)
			assert.ErrorContains(t, err, "filesystem")
			assert.NotContains(t, err.Error(), privateMarker)
			checkDelete("filesystem-local.delete", "/data/bucket/key")
		}
		require.NoError(t, p.Init(ctx, map[string]any{"backend": "local"}))
		checkDelete("filesystem-local.delete", "bucket/key")
	})

	t.Run("concurrent snapshots", func(t *testing.T) {
		ctx := t.Context()
		client := &sdk.HostClient{}
		p.SetHostClient(client)
		require.Same(t, client, p.host)
		p.SetHostClient(nil)
		require.NoError(t, p.Init(ctx, map[string]any{"backend": "local"}))
		var wg sync.WaitGroup
		wg.Go(func() {
			for range 100 {
				p.SetHostClient(nil)
				assert.NoError(t, p.Init(ctx, map[string]any{"backend": "s3"}))
				assert.NoError(t, p.Init(ctx, map[string]any{"backend": "local"}))
			}
		})
		for range 100 {
			_, err := p.HandleOperation(ctx, "delete", map[string]any{"path": "bucket/key"})
			assert.ErrorIs(t, err, errFilesystemHostUnavailable)
		}
		wg.Wait()
	})
}

func TestFilesystemDelegatesPortableOperations(t *testing.T) {
	ctx := t.Context()
	p := NewFilesystemPlugin()
	require.NoError(t, p.Init(ctx, map[string]any{"backend": "local", "root": "/data"}))
	const literal = "$(echo x); ' | & $HOME"
	metadata := map[string]any{"label": literal}
	for _, tc := range []struct {
		name, operation         string
		inputs, forwarded, data map[string]any
	}{
		{
			"inline write", "filesystem-local.write",
			map[string]any{"path": "out", "content": literal, "metadata": metadata, "content_type": "text/plain"},
			map[string]any{"path": "/data/out", "content": literal, "metadata": metadata, "content_type": "text/plain"},
			map[string]any{"uri": "file:///data/out", "size": 23, "etag": "tag"},
		},
		{
			"source write", "filesystem-s3.write",
			map[string]any{"uri": "s3://bucket/out", "source": "in"},
			map[string]any{"uri": "s3://bucket/out", "source": "/data/in"},
			map[string]any{"uri": "s3://bucket/out", "size": 0},
		},
		{
			"inline read", "filesystem-gcs.read",
			map[string]any{"uri": "gs://bucket/in", "max_bytes": 3},
			map[string]any{"uri": "gs://bucket/in", "max_bytes": 3},
			map[string]any{"size": 3, "content": "abc"},
		},
		{
			"download", "filesystem-azure.read",
			map[string]any{"uri": "azblob://bucket/in", "destination": "out"},
			map[string]any{"uri": "azblob://bucket/in", "destination": "/data/out"},
			map[string]any{"size": 3, "path": "/data/out"},
		},
		{
			"file URI", "filesystem-local.delete",
			map[string]any{"uri": "file:///data/./old"},
			map[string]any{"uri": "file:///data/old"},
			map[string]any{"ok": true},
		},
		{
			"override", "filesystem-s3.list",
			map[string]any{"backend": "s3", "path": "bucket", "prefix": literal, "max_keys": 1},
			map[string]any{"path": "bucket", "prefix": literal, "max_keys": 1},
			map[string]any{"entries": []any{map[string]any{"uri": "s3://bucket/item"}}},
		},
		{
			"signed URL", "filesystem-s3.presign",
			map[string]any{"uri": "s3://bucket/in", "expires": 60},
			map[string]any{"uri": "s3://bucket/in", "expires": 60},
			map[string]any{"url": privateMarker, "expires_at": "2030-01-01T00:00:00Z"},
		},
		{
			"cross backend", "filesystem-gcs.copy",
			map[string]any{"source_uri": "s3://bucket/in", "destination_uri": "gs://other/out", "metadata": metadata},
			map[string]any{"source_uri": "s3://bucket/in", "destination_uri": "gs://other/out", "metadata": metadata},
			map[string]any{"ok": true, "destination_uri": "gs://other/out"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, err := json.Marshal(tc.inputs)
			require.NoError(t, err)
			data := maps.Clone(tc.data)
			data["private"] = privateMarker
			if tc.operation == "filesystem-s3.list" {
				data["entries"] = []any{map[string]any{"uri": "s3://bucket/item", "metadata": map[string]any{"private": privateMarker}}}
			}
			host := &filesystemRecorder{result: sdk.NewSuccessResult(privateMarker, data)}
			p.host = host
			_, verb, _ := strings.Cut(tc.operation, ".")
			result, err := p.HandleOperation(ctx, verb, tc.inputs)
			require.NoError(t, err)
			assert.Equal(t, 1, host.calls)
			assert.Same(t, ctx, host.ctx)
			assert.Equal(t, tc.operation, host.operation)
			assert.Equal(t, tc.forwarded, host.inputs)
			after, err := json.Marshal(tc.inputs)
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after))
			assert.Equal(t, sdk.NewSuccessResult("filesystem operation completed", tc.data), result)
		})
	}

	for _, tc := range []struct {
		name, verb string
		inputs     map[string]any
	}{
		{"unknown", privateMarker, map[string]any{"path": "out"}},
		{"missing locator", "read", nil},
		{"blank path", "delete", map[string]any{"path": " "}},
		{"two locators", "list", map[string]any{"uri": "gs://bucket", "path": "bucket"}},
		{"cloud port", "read", map[string]any{"uri": "s3://bucket:443/key"}},
		{"scheme conflict", "read", map[string]any{"backend": "s3", "uri": "gs://bucket/key"}},
		{"missing body", "write", map[string]any{"path": "out"}},
		{"two bodies", "write", map[string]any{"path": "out", "content": privateMarker, "source": "in"}},
		{"outside root", "write", map[string]any{"path": "out", "source": "../in"}},
		{"invalid expiry", "presign", map[string]any{"uri": "s3://bucket/key", "expires": privateMarker}},
		{"copy override", "copy", map[string]any{"backend": "gcs", "source_uri": "s3://bucket/in", "destination_uri": "gs://other/out"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &filesystemRecorder{}
			p.host = host
			result, err := p.HandleOperation(ctx, tc.verb, tc.inputs)
			assert.Zero(t, host.calls)
			assert.Nil(t, result)
			require.ErrorIs(t, err, sdk.ErrInvalidInput)
			assert.ErrorContains(t, err, "filesystem")
			assert.NotContains(t, err.Error(), privateMarker)
		})
	}
}

func TestFilesystemReportsAdapterFailures(t *testing.T) {
	ctx := t.Context()
	p := NewFilesystemPlugin()
	require.NoError(t, p.Init(ctx, map[string]any{"backend": "local"}))
	inputs := map[string]any{"uri": "gs://bucket/item"}
	t.Run("missing and cleared client", func(t *testing.T) {
		host := &filesystemRecorder{}
		for range 2 {
			result, err := p.HandleOperation(ctx, "read", inputs)
			assert.Nil(t, result)
			assert.ErrorIs(t, err, errFilesystemHostUnavailable)
			assert.NotErrorIs(t, err, sdk.ErrOperationFailed)
			p.host = host
			p.SetHostClient(nil)
		}
		assert.Zero(t, host.calls)
	})
	coded := func(code sdk.DelegationErrorCode) error {
		return fmt.Errorf("%s: %w", privateMarker, &sdk.DelegationError{Code: code, Message: privateMarker})
	}
	const unavailable = "filesystem adapter unavailable for filesystem-gcs"
	const failed = "filesystem adapter execution failed"
	const malformed = "malformed filesystem adapter result"
	for _, tc := range []struct {
		name, verb string
		cause      error
		reply      *sdk.OperationResult
		want       error
		message    string
	}{
		{"missing", "presign", coded(sdk.DelegationErrorCodeTargetMissing), nil, sdk.ErrOperationFailed, unavailable},
		{"disabled", "presign", coded(sdk.DelegationErrorCodeDisabled), nil, sdk.ErrOperationFailed, unavailable},
		{"unavailable", "presign", coded(sdk.DelegationErrorCodeTargetUnavailable), nil, sdk.ErrOperationFailed, unavailable},
		{"unsupported", "presign", coded(sdk.DelegationErrorCodeOperationUnknown), nil, sdk.ErrOperationFailed, "filesystem presign unsupported"},
		{"missing verb", "read", coded(sdk.DelegationErrorCodeOperationUnknown), nil, sdk.ErrOperationFailed, "filesystem adapter missing read"},
		{"invalid request", "read", coded(sdk.DelegationErrorCodeInvalidRequest), nil, sdk.ErrInvalidInput, "filesystem"},
		{"denied", "read", coded(sdk.DelegationErrorCodeDenied), nil, sdk.ErrOperationFailed, "filesystem delegation denied"},
		{"scope", "read", coded(sdk.DelegationErrorCodeScopeInvalid), nil, sdk.ErrOperationFailed, "filesystem scope invalid"},
		{"cycle", "read", coded(sdk.DelegationErrorCodeCycle), nil, sdk.ErrOperationFailed, "filesystem delegation cycle"},
		{"unknown code", "read", coded(privateMarker), nil, sdk.ErrOperationFailed, failed},
		{"transport", "read", errors.New(privateMarker), nil, sdk.ErrOperationFailed, failed},
		{"coded cancellation", "read", coded(sdk.DelegationErrorCodeCanceled), nil, context.Canceled, ""},
		{"coded deadline", "read", coded(sdk.DelegationErrorCodeDeadlineExceeded), nil, context.DeadlineExceeded, ""},
		{"wrapped cancellation", "read", fmt.Errorf("%s: %w", privateMarker, context.Canceled), nil, context.Canceled, ""},
		{"wrapped deadline", "read", fmt.Errorf("%s: %w", privateMarker, context.DeadlineExceeded), nil, context.DeadlineExceeded, ""},
		{"cancellation precedence", "read", errors.Join(coded(sdk.DelegationErrorCodeDenied), context.Canceled), nil, context.Canceled, ""},
		{"nil reply", "read", nil, nil, sdk.ErrOperationFailed, malformed},
		{"wrong read mode", "read", nil, sdk.NewSuccessResult(privateMarker, map[string]any{"size": 1, "path": privateMarker}), sdk.ErrOperationFailed, malformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &filesystemRecorder{result: tc.reply, err: tc.cause}
			p.host = host
			result, err := p.HandleOperation(ctx, tc.verb, inputs)
			assert.Equal(t, 1, host.calls)
			assert.Equal(t, "filesystem-gcs."+tc.verb, host.operation)
			assert.Nil(t, result)
			require.Error(t, err)
			assert.ErrorIs(t, err, tc.want)
			if tc.message != "" {
				assert.ErrorContains(t, err, tc.message)
			}
			for _, other := range []error{sdk.ErrInvalidInput, sdk.ErrOperationFailed, context.Canceled, context.DeadlineExceeded} {
				if other != tc.want {
					assert.NotErrorIs(t, err, other)
				}
			}
			assert.NotContains(t, err.Error(), privateMarker)
			if tc.cause != nil {
				assert.NotErrorIs(t, err, tc.cause)
			}
			var delegation *sdk.DelegationError
			assert.False(t, errors.As(err, &delegation))
		})
	}
	t.Run("rejected cross-provider copy", func(t *testing.T) {
		host := &filesystemRecorder{result: &sdk.OperationResult{Success: false, Output: privateMarker, Error: privateMarker, Data: map[string]any{"private": privateMarker}}}
		p.host = host
		result, err := p.HandleOperation(ctx, "copy", map[string]any{"source_uri": "s3://bucket/in", "destination_uri": "gs://other/out"})
		require.NoError(t, err)
		assert.Equal(t, 1, host.calls)
		assert.Equal(t, "filesystem-gcs.copy", host.operation)
		assert.Equal(t, sdk.NewErrorResult("filesystem adapter reported failure"), result)
	})
}

func TestFilesystemRejectsInvalidAdapterResults(t *testing.T) {
	p := NewFilesystemPlugin()
	require.NoError(t, p.Init(t.Context(), map[string]any{"backend": "s3"}))
	entry := map[string]any{"uri": "s3://bucket/key"}
	for _, tc := range []struct {
		name, verb   string
		inputs, data map[string]any
	}{
		{"invalid returned URI", "write", map[string]any{"content": "hello"}, map[string]any{"size": 5, "uri": privateMarker}},
		{"reported size", "read", map[string]any{"max_bytes": 1}, map[string]any{"size": 5, "content": "hello"}},
		{"inline byte length", "read", map[string]any{"max_bytes": float64(1)}, map[string]any{"size": 1, "content": "é"}},
		{"download size", "read", map[string]any{"max_bytes": uint64(1), "destination": "out"}, map[string]any{"size": 2.0, "path": "out"}},
		{"entry count", "list", map[string]any{"max_keys": 1.0}, map[string]any{"entries": []any{entry, entry}}},
		{"invalid URL", "presign", nil, map[string]any{"url": "not-a-url", "expires_at": "2030-01-01T00:00:00Z"}},
		{"invalid expiry", "presign", nil, map[string]any{"url": privateMarker, "expires_at": "later"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputs := maps.Clone(entry)
			maps.Copy(inputs, tc.inputs)
			host := &filesystemRecorder{result: sdk.NewSuccessResult(privateMarker, tc.data)}
			p.host = host
			result, err := p.HandleOperation(t.Context(), tc.verb, inputs)
			require.Equal(t, 1, host.calls)
			require.ErrorIs(t, err, sdk.ErrOperationFailed)
			if tc.verb == "read" {
				assert.ErrorContains(t, err, "read result exceeds max_bytes")
			}
			assert.Nil(t, result)
			assert.NotContains(t, err.Error(), privateMarker)
		})
	}
}
