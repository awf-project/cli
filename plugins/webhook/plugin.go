package webhook

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/awf-project/cli/pkg/httpx"
	"github.com/awf-project/cli/pkg/plugin/sdk"
)

var (
	_ sdk.Plugin                  = (*WebhookPlugin)(nil)
	_ sdk.OperationProvider       = (*WebhookPlugin)(nil)
	_ sdk.OperationSchemaProvider = (*WebhookPlugin)(nil)
)

type webhookSettings struct {
	secret  string
	baseURL string
}

// WebhookPlugin handles signed deliveries and GitHub webhook registration.
type WebhookPlugin struct {
	sdk.BasePlugin
	doer     httpx.HTTPDoer
	mu       sync.RWMutex
	settings webhookSettings
}

func NewWebhookPlugin() *WebhookPlugin {
	return NewWebhookPluginWithHTTPDoer(nil)
}

func NewWebhookPluginWithHTTPDoer(doer httpx.HTTPDoer) *WebhookPlugin {
	if doer == nil {
		doer = &http.Client{CheckRedirect: rejectHookRedirect}
	}
	return &WebhookPlugin{
		BasePlugin: sdk.BasePlugin{PluginName: "webhook", PluginVersion: "1.0.0"},
		doer:       doer,
	}
}

func (p *WebhookPlugin) Init(ctx context.Context, config map[string]any) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("webhook initialization: %w", err)
	}
	var next webhookSettings
	if raw, present := config["secret"]; present {
		secret, ok := raw.(string)
		if !ok || secret == "" {
			return invalidInput("secret")
		}
		next.secret = secret
	}
	if raw, present := config["awf_base_url"]; present {
		base, ok := raw.(string)
		if !ok || !validWebhookURL(base, false) {
			return invalidInput("awf_base_url")
		}
		next.baseURL = base
	}
	p.mu.Lock()
	p.settings = next
	p.mu.Unlock()
	return nil
}

func (p *WebhookPlugin) snapshot() webhookSettings {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.settings
}
