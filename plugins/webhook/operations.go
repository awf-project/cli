package webhook

import (
	"context"
	"errors"
	"fmt"

	"github.com/awf-project/cli/pkg/plugin/sdk"
)

func (p *WebhookPlugin) Operations() []string {
	return []string{"verify", "parse", "event_type", "build_awf_url", "register"}
}

func (p *WebhookPlugin) GetOperationSchema(name string) (sdk.OperationMeta, bool) {
	const str = sdk.InputTypeString
	meta := sdk.OperationMeta{MetadataAvailable: true}
	switch name {
	case "verify":
		meta.Description = "Verify a webhook signature using SHA-256 or legacy SHA-1."
		meta.Inputs = []sdk.InputMeta{
			{Name: "payload", Type: str, Required: true},
			{Name: "signature", Type: str, Required: true},
			{Name: "secret", Type: str, Description: "Required unless a verification secret is configured."},
			{Name: "algorithm", Type: str, HasDefault: true, Default: `"sha256"`},
			{Name: "prefix", Type: str, HasDefault: true, Default: `""`, Description: "Literal signature prefix."},
		}
		meta.Outputs = []sdk.OutputMeta{{Name: "valid", Type: sdk.InputTypeBoolean}, {Name: "algorithm", Type: str}}
	case "parse":
		meta.Description = "Decode a delivery. The runtime body can be any JSON value or a form object of ordered string lists."
		meta.Inputs = []sdk.InputMeta{
			{Name: "payload", Type: str, Required: true},
			{Name: "content_type", Type: str, HasDefault: true, Default: `"application/json"`},
		}
		meta.Outputs = []sdk.OutputMeta{{Name: "content_type", Type: str}}
	case "event_type":
		meta.Description = "Identify a GitHub event from delivery headers."
		meta.Inputs = []sdk.InputMeta{
			{Name: "provider", Type: str, Required: true},
			{Name: "headers", Type: sdk.InputTypeObject, Required: true, Description: "Header names with string values."},
			{Name: "body", Type: sdk.InputTypeObject, Description: "Ignored for routing."},
		}
		meta.Outputs = []sdk.OutputMeta{{Name: "event_type", Type: str}, {Name: "delivery_id", Type: str, Description: "Included when the delivery header is present."}}
	case "build_awf_url":
		meta.Description = "Build the run URL for a scoped workflow."
		meta.Inputs = []sdk.InputMeta{
			{Name: "base_url", Type: str, Description: "Required unless awf_base_url is configured."},
			{Name: "scope", Type: str, Required: true},
			{Name: "workflow", Type: str, Required: true},
		}
		meta.Outputs = []sdk.OutputMeta{{Name: "url", Type: str}}
	case "register":
		meta.Description = "Register an HTTPS webhook with GitHub."
		meta.Inputs = []sdk.InputMeta{
			{Name: "provider", Type: str, Required: true},
			{Name: "target_url", Type: str, Required: true},
			{Name: "events", Type: sdk.InputTypeArray, Required: true, Description: "At least one nonempty event name string."},
			{Name: "repository", Type: str, Required: true, Description: "Required for GitHub in owner/repo format."},
			{Name: "secret", Type: str, Description: "Optional signing secret for the new webhook."},
		}
		meta.Outputs = []sdk.OutputMeta{{Name: "webhook_id", Type: str, Description: "Decimal webhook ID."}, {Name: "url", Type: str, Description: "Callback URL."}}
	default:
		return sdk.OperationMeta{}, false
	}
	return meta, true
}

func invalidInput(field string) error {
	return fmt.Errorf("%w: %s", sdk.ErrInvalidInput, field)
}

// Decode only declared fields so diagnostics never contain caller-supplied keys.
type webhookArgs struct {
	text    map[string]string
	headers map[string]any
	events  []any
}

func decodeArgs(fields []sdk.InputMeta, inputs map[string]any) (webhookArgs, error) {
	args := webhookArgs{text: make(map[string]string)}
	seen := 0
	for i := range fields {
		field := &fields[i]
		raw, present := inputs[field.Name]
		if !present {
			if field.Required {
				return args, invalidInput(field.Name)
			}
			continue
		}
		seen++
		switch field.Type {
		case sdk.InputTypeObject:
			obj, ok := raw.(map[string]any)
			if !ok || obj == nil {
				return args, invalidInput(field.Name)
			}
			if field.Name == "headers" {
				args.headers = obj
			}
		case sdk.InputTypeArray:
			events, ok := raw.([]any)
			if !ok {
				return args, invalidInput(field.Name)
			}
			args.events = events
		default:
			value, ok := raw.(string)
			if !ok || (value == "" && field.Name != "prefix" && field.Name != "payload") {
				return args, invalidInput(field.Name)
			}
			args.text[field.Name] = value
		}
	}
	if seen != len(inputs) {
		return args, invalidInput("unexpected input or token")
	}
	return args, nil
}

func (p *WebhookPlugin) HandleOperation(ctx context.Context, name string, inputs map[string]any) (*sdk.OperationResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("webhook operation: %w", err)
	}
	meta, ok := p.GetOperationSchema(name)
	if !ok {
		return nil, invalidInput("operation")
	}
	args, err := decodeArgs(meta.Inputs, inputs)
	if err != nil {
		return nil, err
	}
	s := args.text
	switch name {
	case "verify":
		secret, provided := s["secret"]
		if !provided {
			secret = p.snapshot().secret
		}
		if secret == "" {
			return nil, invalidInput("secret")
		}
		valid, algo, verifyErr := verifySignedPayload(s["payload"], s["signature"], secret, s["algorithm"], s["prefix"])
		if verifyErr != nil {
			return nil, invalidInput("payload, signature, prefix or algorithm")
		}
		return sdk.NewSuccessResult("", map[string]any{"valid": valid, "algorithm": algo}), nil
	case "parse":
		body, media, parseErr := parseWebhookBody(s["payload"], s["content_type"])
		if parseErr != nil {
			return nil, invalidInput("payload or content_type")
		}
		return sdk.NewSuccessResult("", map[string]any{"body": body, "content_type": media}), nil
	case "event_type":
		event, id, eventErr := githubEventHeaders(s["provider"], args.headers)
		if eventErr != nil {
			return nil, invalidInput("provider or headers")
		}
		data := map[string]any{"event_type": event}
		if id != nil {
			data["delivery_id"] = *id
		}
		return sdk.NewSuccessResult("", data), nil
	case "build_awf_url":
		base, provided := s["base_url"]
		if !provided {
			base = p.snapshot().baseURL
		}
		url, urlErr := buildWorkflowRunURL(base, s["scope"], s["workflow"])
		if urlErr != nil {
			return nil, invalidInput("base_url, scope or workflow")
		}
		return sdk.NewSuccessResult("", map[string]any{"url": url}), nil
	case "register":
		return p.register(ctx, args)
	default:
		return nil, invalidInput("operation")
	}
}

func (p *WebhookPlugin) register(ctx context.Context, args webhookArgs) (*sdk.OperationResult, error) {
	s := args.text
	var secret *string
	if value, provided := s["secret"]; provided {
		secret = &value
	}
	id, url, err := registerGitHubWebhook(ctx, p.doer, s["provider"], s["target_url"], s["repository"], args.events, secret)
	switch {
	case err == nil:
		return sdk.NewSuccessResult("", map[string]any{"webhook_id": id, "url": url}), nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, fmt.Errorf("webhook registration: %w", err)
	case errors.Is(err, errProviderFailure):
		return sdk.NewErrorResult("GitHub webhook registration failed"), nil
	default:
		return nil, invalidInput("provider, target_url, repository, events, secret or authorization")
	}
}
