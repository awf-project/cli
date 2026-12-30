package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

const (
	hookBase    = "https://hooks.example/edge"
	hookPayload = "payload-marker"
	hookAuthEnv = "AWF_WEBHOOK_GITHUB_TOKEN"
)

func expectSilentPlugin(t *testing.T) {
	t.Helper()
	// Capture real diagnostics without printing their contents on failure.
	f, err := os.CreateTemp(t.TempDir(), "plugin")
	require.NoError(t, err)
	stdout, stderr, writer := os.Stdout, os.Stderr, log.Writer()
	os.Stdout, os.Stderr = f, f
	log.SetOutput(f)
	t.Cleanup(func() {
		log.SetOutput(writer)
		os.Stdout, os.Stderr = stdout, stderr
		info, statErr := f.Stat()
		require.NoError(t, f.Close())
		require.NoError(t, statErr)
		assert.Zero(t, info.Size(), "unexpected plugin diagnostics")
	})
}

func checkPrivate(t *testing.T, v any) {
	t.Helper()
	s := fmt.Sprint(v)
	for _, marker := range []string{"-marker", hookBase, testSignature(hookPayload), "c6e42a042fe1efed", "Bearer "} {
		if strings.Contains(s, marker) {
			t.Fatal("sensitive content in public diagnostic or metadata")
		}
	}
}

func expectSuccess(t *testing.T, p *WebhookPlugin, name string, in, want map[string]any) {
	t.Helper()
	result, err := p.HandleOperation(t.Context(), name, in)
	assert.True(t, err == nil, "unexpected operation error")
	if !assert.True(t, result != nil, "missing operation result") {
		return
	}
	expected := sdk.NewSuccessResult("", want)
	if name == "parse" {
		// url.Values and ordinary maps represent the same ordered lists over RPC.
		gotJSON, gotErr := json.Marshal(result)
		wantJSON, wantErr := json.Marshal(expected)
		assert.True(t, gotErr == nil && wantErr == nil && bytes.Equal(gotJSON, wantJSON), "incorrect parse envelope or data")
		return
	}
	assert.True(t, reflect.DeepEqual(result, expected), "incorrect success envelope or data")
	if name == "register" {
		id, ok := result.Data["webhook_id"].(string)
		assert.True(t, ok && id == "9007199254740993", "imprecise webhook ID")
	}
}

func expectInvalid(t *testing.T, p *WebhookPlugin, name string, in map[string]any, field string) {
	t.Helper()
	result, err := p.HandleOperation(t.Context(), name, in)
	checkPrivate(t, err)
	if !assert.True(t, result == nil && errors.Is(err, sdk.ErrInvalidInput), "expected invalid input and no result") {
		return
	}
	message := strings.ToLower(err.Error())
	if field == "" {
		assert.True(t, strings.Contains(message, "token") || strings.Contains(message, "auth"), "missing authorization diagnostic")
		return
	}
	assert.True(t, strings.Contains(message, field), "missing field diagnostic for %s", field)
}

func TestWebhookOperationContracts(t *testing.T) {
	expectSilentPlugin(t)
	t.Setenv(hookAuthEnv, "")
	p := NewWebhookPlugin()
	t.Run("identity", func(t *testing.T) {
		assert.True(t, p.Name() == "webhook" && p.Version() == "1.0.0")
		client, ok := p.doer.(*http.Client)
		require.True(t, ok && client != nil && client.CheckRedirect != nil, "missing redirect policy")
		assert.True(t, errors.Is(client.CheckRedirect(&http.Request{}, nil), http.ErrUseLastResponse))
		assert.True(t, p.Shutdown(t.Context()) == nil)
	})
	t.Run("schemas", testWebhookSchemas)
	t.Run("local operations", func(t *testing.T) {
		for _, tc := range []struct {
			label, name string
			in, want    map[string]any
		}{
			{"default digest", "verify", map[string]any{"payload": hookPayload, "signature": testSignature(hookPayload), "secret": testKey}, map[string]any{"valid": true, "algorithm": "sha256"}},
			{"literal prefix", "verify", map[string]any{"payload": "  {\"payload-marker\":true} \n", "signature": "[v1]=c6e42a042fe1efed580be65f77456514bb22e62e", "prefix": "[v1]=", "algorithm": "sha1", "secret": testKey}, map[string]any{"valid": true, "algorithm": "sha1"}},
			{"JSON", "parse", map[string]any{"payload": `["payload-marker",true]`}, map[string]any{"body": []any{hookPayload, true}, "content_type": jsonMedia}},
			{"form", "parse", map[string]any{"payload": "key=first&key=last", "content_type": formMedia + "; charset=utf-8"}, map[string]any{"body": map[string][]string{"key": {"first", "last"}}, "content_type": formMedia}},
			{"headers win", "event_type", map[string]any{"provider": "github", "headers": map[string]any{"X-GitHub-Event": "push", "X-GitHub-Delivery": "header-marker"}, "body": map[string]any{"event_type": "delete", "delivery_id": "other"}}, map[string]any{"event_type": "push", "delivery_id": "header-marker"}},
			{"no delivery", "event_type", map[string]any{"provider": "github", "headers": map[string]any{"X-GitHub-Event": "create"}}, map[string]any{"event_type": "create"}},
			{"explicit URL", "build_awf_url", map[string]any{"scope": "my pack", "workflow": "build #1", "base_url": hookBase}, map[string]any{"url": hookTarget}},
		} {
			t.Run(tc.label, func(t *testing.T) { expectSuccess(t, p, tc.name, tc.in, tc.want) })
		}
	})
	t.Run("independent results", func(t *testing.T) {
		in := map[string]any{"payload": `{"value":"payload-marker"}`}
		first, err := p.HandleOperation(t.Context(), "parse", in)
		require.True(t, err == nil && first != nil)
		body, ok := first.Data["body"].(map[string]any)
		require.True(t, ok && body != nil)
		body["value"] = "changed"
		first.Data["extra"] = true
		expectSuccess(t, p, "parse", in, map[string]any{"body": map[string]any{"value": hookPayload}, "content_type": jsonMedia})
	})
	t.Run("validation", testWebhookValidation)
	t.Run("registration", testWebhookRegistration)
	t.Run("context", testWebhookContext)
}

func testWebhookSchemas(t *testing.T) {
	p := NewWebhookPlugin()
	require.True(t, p.Init(t.Context(), map[string]any{"secret": testKey, "awf_base_url": hookBase}) == nil)
	type field struct {
		name, kind string
		required   bool
		def        string
	}
	const str = sdk.InputTypeString
	required := func(name string) field { return field{name, str, true, ""} }
	optional := func(name string) field { return field{name, str, false, ""} }
	schemas := map[string]struct {
		inputs  []field
		outputs map[string]string
	}{
		"verify":        {[]field{required("payload"), required("signature"), optional("secret"), {"algorithm", str, false, `"sha256"`}, {"prefix", str, false, `""`}}, map[string]string{"valid": sdk.InputTypeBoolean, "algorithm": str}},
		"parse":         {[]field{required("payload"), {"content_type", str, false, `"application/json"`}}, map[string]string{"content_type": str}},
		"event_type":    {[]field{required("provider"), {"headers", sdk.InputTypeObject, true, ""}, {"body", sdk.InputTypeObject, false, ""}}, map[string]string{"event_type": str, "delivery_id": str}},
		"build_awf_url": {[]field{optional("base_url"), required("scope"), required("workflow")}, map[string]string{"url": str}},
		"register":      {[]field{required("provider"), required("target_url"), {"events", sdk.InputTypeArray, true, ""}, required("repository"), optional("secret")}, map[string]string{"webhook_id": str, "url": str}},
	}
	ops := p.Operations()
	checkPrivate(t, ops)
	assert.ElementsMatch(t, []string{"verify", "parse", "event_type", "build_awf_url", "register"}, ops)
	for name, want := range schemas {
		t.Run(name, func(t *testing.T) {
			meta, ok := p.GetOperationSchema(name)
			require.True(t, ok)
			checkPrivate(t, meta)
			inputs := make([]field, 0, len(meta.Inputs))
			for i := range meta.Inputs {
				m := &meta.Inputs[i]
				inputs = append(inputs, field{m.Name, m.Type, m.Required, m.Default})
				assert.Equal(t, m.Default != "", m.HasDefault)
				if (name == "verify" && m.Name == "secret") || m.Name == "base_url" || m.Name == "repository" {
					assert.NotEmpty(t, strings.TrimSpace(m.Description+" "+meta.Description))
				}
			}
			assert.Len(t, inputs, len(want.inputs))
			for _, f := range want.inputs {
				assert.True(t, slices.Contains(inputs, f), "incorrect input %s", f.name)
			}
			outputs := map[string]string{}
			for i := range meta.Outputs {
				m := &meta.Outputs[i]
				outputs[m.Name] = m.Type
				assert.NotEmpty(t, m.Type, "missing output type for %s", m.Name)
			}
			if name == "parse" {
				assert.Contains(t, meta.Description, "body can be any JSON value or a form object of ordered string lists")
			}
			assert.Equal(t, len(want.outputs), len(meta.Outputs))
			assert.True(t, maps.Equal(outputs, want.outputs), "incorrect output schema")
		})
	}
	for _, name := range []string{"unknown-marker", "webhook.verify"} {
		meta, ok := p.GetOperationSchema(name)
		assert.True(t, !ok && reflect.DeepEqual(meta, sdk.OperationMeta{}))
	}
}

func registrationInputs() map[string]any {
	return map[string]any{"provider": "github", "target_url": hookTarget, "repository": "owner/repo", "events": []any{"push", "issues"}}
}

func testWebhookValidation(t *testing.T) {
	calls := 0
	p := NewWebhookPluginWithHTTPDoer(hookDoer(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("transport-marker")
	}))
	in := registrationInputs()
	in["token"] = hookToken
	expectInvalid(t, p, "register", registrationInputs(), "")
	expectInvalid(t, p, "register", in, "")
	t.Setenv(hookAuthEnv, hookToken)
	for _, tc := range []struct {
		name, field string
		inputs      map[string]any
	}{
		{"unknown-marker", "operation", nil},
		{"webhook.parse", "operation", map[string]any{"payload": "true"}},
		{"parse", "payload", nil},
		{"parse", "payload", map[string]any{"payload": false}},
		{"parse", "payload", map[string]any{"payload": hookPayload}},
		{"parse", "content_type", map[string]any{"payload": "true", "content_type": false}},
		{"verify", "signature", map[string]any{"payload": hookPayload, "signature": "signature-marker", "secret": testKey}},
		{"verify", "algorithm", map[string]any{"payload": hookPayload, "signature": testSignature(hookPayload), "algorithm": "bad-marker", "secret": testKey}},
		{"verify", "prefix", map[string]any{"payload": hookPayload, "signature": testSignature(hookPayload), "prefix": true, "secret": testKey}},
		{"event_type", "headers", map[string]any{"provider": "github", "headers": map[string]any{"X-GitHub-Event": true}}},
		{"event_type", "body", map[string]any{"provider": "github", "headers": map[string]any{"X-GitHub-Event": "header-marker"}, "body": []any{}}},
		{"build_awf_url", "workflow", map[string]any{"scope": "team", "workflow": "..", "base_url": hookBase}},
	} {
		t.Run(tc.name+" "+tc.field, func(t *testing.T) { expectInvalid(t, p, tc.name, tc.inputs, tc.field) })
	}
	for _, tc := range []struct {
		field string
		value any
	}{
		{"provider", "bad-marker"},
		{"target_url", "http://hooks.example"},
		{"repository", nil},
		{"repository", "bad-marker"},
		{"events", "push"},
		{"events", []any{}},
		{"events", []any{"push", ""}},
		{"events", []any{1}},
		{"secret", ""},
		{"secret", true},
	} {
		t.Run("register "+tc.field, func(t *testing.T) {
			args := registrationInputs()
			if tc.value == nil {
				delete(args, tc.field)
			} else {
				args[tc.field] = tc.value
			}
			expectInvalid(t, p, "register", args, tc.field)
		})
	}
	assert.Zero(t, calls)
}

func testWebhookRegistration(t *testing.T) {
	t.Setenv(hookAuthEnv, hookToken)
	const big = "9007199254740993"
	reply := strings.Replace(hookReply, `"id":1`, `"id":`+big, 1)
	var calls int
	var secret string
	p := NewWebhookPluginWithHTTPDoer(hookDoer(func(req *http.Request) (*http.Response, error) {
		calls++
		var body struct {
			Config map[string]any
			Events []any
		}
		require.True(t, json.NewDecoder(req.Body).Decode(&body) == nil)
		got, present := body.Config["secret"]
		assert.True(t, present == (secret != "") && (!present || got == secret), "wrong registration secret")
		assert.True(t, body.Config["url"] == hookTarget && reflect.DeepEqual(body.Events, []any{"push", "issues"}))
		assert.True(t, req.URL.Path == "/repos/owner/repo/hooks" && req.Header.Get("Authorization") == "Bearer "+hookToken)
		return hookResponse(http.StatusCreated, reply), nil
	}))
	require.True(t, p.Init(t.Context(), map[string]any{"secret": testKey}) == nil)
	for _, value := range []string{hookSecret, ""} {
		secret = value
		args := registrationInputs()
		if value != "" {
			args["secret"] = value
		}
		expectSuccess(t, p, "register", args, map[string]any{"webhook_id": big, "url": hookTarget})
	}
	assert.Equal(t, 2, calls)
	for _, tc := range []struct {
		label  string
		status int
		body   string
	}{
		{"transport", 0, ""},
		{"status", http.StatusForbidden, hookReply},
		{"malformed", 201, "response-marker"},
		{"missing", 201, strings.Replace(hookReply, `"id":1,`, "", 1)},
		{"zero", 201, strings.Replace(hookReply, ":1", ":0", 1)},
		{"negative", 201, strings.Replace(hookReply, ":1", ":-1", 1)},
		{"fraction", 201, strings.Replace(hookReply, ":1", ":1.5", 1)},
		{"string", 201, strings.Replace(hookReply, ":1", `:"1"`, 1)},
	} {
		t.Run(tc.label, func(t *testing.T) {
			reached := false
			plugin := NewWebhookPluginWithHTTPDoer(hookDoer(func(*http.Request) (*http.Response, error) {
				reached = true
				if tc.status == 0 {
					return nil, errors.New("transport-marker")
				}
				return hookResponse(tc.status, tc.body), nil
			}))
			result, err := plugin.HandleOperation(t.Context(), "register", registrationInputs())
			require.True(t, reached && err == nil && result != nil, "expected provider failure")
			checkPrivate(t, result)
			assert.True(t, strings.TrimSpace(result.Error) != "" && reflect.DeepEqual(result, sdk.NewErrorResult(result.Error)))
		})
	}
}

func hookResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
}

func testWebhookContext(t *testing.T) {
	t.Setenv(hookAuthEnv, hookToken)
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			calls := 0
			p := NewWebhookPluginWithHTTPDoer(hookDoer(func(req *http.Request) (*http.Response, error) {
				calls++
				require.True(t, req.Context().Err() == nil)
				return nil, fmt.Errorf("transport-marker: %w", want)
			}))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cancel()
			if want == context.DeadlineExceeded {
				expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
				defer stop()
				ctx = expired
			}
			for _, name := range []string{"parse", "register"} {
				result, err := p.HandleOperation(ctx, name, registrationInputs())
				checkPrivate(t, err)
				assert.True(t, result == nil && errors.Is(err, want))
			}
			assert.Zero(t, calls)
			result, err := p.HandleOperation(t.Context(), "register", registrationInputs())
			checkPrivate(t, err)
			assert.Equal(t, 1, calls)
			assert.True(t, result == nil && errors.Is(err, want))
		})
	}
}

func TestWebhookConfiguration(t *testing.T) {
	expectSilentPlugin(t)
	t.Setenv(hookAuthEnv, "")
	p := NewWebhookPlugin()
	verify := map[string]any{"payload": hookPayload, "signature": testSignature(hookPayload)}
	build := map[string]any{"scope": "my pack", "workflow": "build #1"}
	valid := map[string]any{"valid": true, "algorithm": "sha256"}
	configuredURL := map[string]any{"url": hookTarget}
	require.True(t, p.Init(t.Context(), map[string]any{}) == nil)
	expectInvalid(t, p, "verify", verify, "secret")
	expectInvalid(t, p, "build_awf_url", build, "base_url")
	settings := map[string]any{"secret": testKey, "awf_base_url": hookBase}
	require.True(t, p.Init(t.Context(), settings) == nil)
	clear(settings)
	expectSuccess(t, p, "verify", verify, valid)
	expectSuccess(t, p, "build_awf_url", build, configuredURL)
	overridden := maps.Clone(verify)
	overridden["secret"] = hookSecret
	expectSuccess(t, p, "verify", overridden, map[string]any{"valid": false, "algorithm": "sha256"})
	urlArgs := maps.Clone(build)
	urlArgs["base_url"] = "https://other.example"
	expectSuccess(t, p, "build_awf_url", urlArgs, map[string]any{"url": "https://other.example/api/workflows/my%20pack/build%20%231/run"})
	for _, tc := range []struct {
		key, field, op string
		args           map[string]any
		value          any
	}{
		{"secret", "secret", "verify", verify, ""},
		{"secret", "secret", "verify", verify, 42},
		{"awf_base_url", "base_url", "build_awf_url", build, ""},
		{"awf_base_url", "base_url", "build_awf_url", build, false},
		{"awf_base_url", "base_url", "build_awf_url", build, "https://user-marker@bad.example"},
	} {
		t.Run("reject "+tc.key, func(t *testing.T) {
			args := maps.Clone(tc.args)
			args[tc.field] = tc.value
			expectInvalid(t, p, tc.op, args, tc.field)
			config := map[string]any{"secret": hookSecret, "awf_base_url": "https://other.example"}
			config[tc.key] = tc.value
			err := p.Init(t.Context(), config)
			checkPrivate(t, err)
			assert.True(t, errors.Is(err, sdk.ErrInvalidInput))
			expectSuccess(t, p, "verify", verify, valid)
			expectSuccess(t, p, "build_awf_url", build, configuredURL)
		})
	}
	t.Run("concurrent updates", func(t *testing.T) {
		checkConcurrentSettings(t, p, build, verify)
	})
}

func checkConcurrentSettings(t *testing.T, p *WebhookPlugin, build, verify map[string]any) {
	var wg sync.WaitGroup
	ctx := t.Context()
	start := make(chan struct{})
	for worker := range 3 {
		wg.Go(func() {
			<-start
			for i := range 100 {
				if worker == 0 {
					base, key := hookBase, testKey
					if i%2 == 0 {
						base, key = "https://other.example", hookSecret
					}
					if p.Init(ctx, map[string]any{"awf_base_url": base, "secret": key}) != nil {
						t.Error("valid update rejected")
						return
					}
					continue
				}
				result, err := p.HandleOperation(ctx, "build_awf_url", maps.Clone(build))
				if err != nil || result == nil || !result.Success || (result.Data["url"] != hookTarget && result.Data["url"] != "https://other.example/api/workflows/my%20pack/build%20%231/run") {
					t.Error("invalid URL snapshot")
					return
				}
				result, err = p.HandleOperation(ctx, "verify", maps.Clone(verify))
				if err != nil || result == nil || !result.Success || result.Data["algorithm"] != "sha256" {
					t.Error("invalid signing snapshot")
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
}
