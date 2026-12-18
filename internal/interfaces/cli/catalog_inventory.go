package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	infrastructurePlugin "github.com/awf-project/cli/internal/infrastructure/pluginmgr"
	"github.com/awf-project/cli/pkg/plugin/sdk"
)

type pluginInventory struct {
	Fingerprint string                   `json:"fingerprint,omitempty"`
	Providers   []inventoryProvider      `json:"providers"`
	Diagnostics []schemaDiagnosticRecord `json:"diagnostics"`
}

type inventoryProvider struct {
	Provider     string                         `json:"provider"`
	Version      string                         `json:"plugin_version"`
	Enabled      bool                           `json:"enabled"`
	Status       string                         `json:"status"`
	Protocol     int                            `json:"metadata_protocol,omitempty"`
	Versions     []string                       `json:"workflow_versions,omitempty"`
	Capabilities map[string]inventoryCapability `json:"capabilities"`
}

type inventoryCapability struct {
	Status string          `json:"status"`
	Forms  []inventoryForm `json:"forms,omitempty"`
}

type inventoryForm struct {
	sdk.AuthoringForm
	Step *catalogStep `json:"step,omitempty"`
}

func loadPluginInventory(ctx context.Context, cfg *Config, catalog *catalogResponse) (*pluginInventory, error) {
	scan, err := infrastructurePlugin.ScanMetadata(ctx, getPluginSearchPaths(cfg), cfg.StoragePath, schemaHostVersion())
	if err != nil {
		return nil, err
	}

	inventory := &pluginInventory{Providers: []inventoryProvider{}, Diagnostics: []schemaDiagnosticRecord{}}
	for _, issue := range scan.Issues {
		inventory.warn("plugins", issue, "Check plugin manifests, search precedence, size limits and local installation permissions.")
	}
	reserved := map[string]bool{}
	if catalog.Core != nil {
		for i := range catalog.Core.Operations {
			owner, _, _ := strings.Cut(catalog.Core.Operations[i].Name, ".")
			if reserved[owner] {
				continue
			}
			reserved[owner] = true
			inventory.Providers = append(inventory.Providers, inventoryProvider{
				Provider: owner, Version: Version, Status: "builtin",
				Enabled:      !slices.Contains(scan.Disabled, owner) && !slices.Contains(scan.Issues, "state_unavailable"),
				Capabilities: map[string]inventoryCapability{pluginmodel.CapabilityOperations: {Status: "core"}},
			})
		}
	}
	for i := range scan.Plugins {
		p := &scan.Plugins[i]
		if reserved[p.Name] {
			inventory.warn("plugins."+p.Name, "duplicate_provider", "Use a provider ID distinct from built-ins.")
			continue
		}
		inventory.addProvider(p, catalog)
	}
	slices.SortFunc(inventory.Providers, func(a, b inventoryProvider) int { return strings.Compare(a.Provider, b.Provider) })
	data, err := json.Marshal(inventory)
	if err != nil {
		return nil, fmt.Errorf("encode plugin inventory: %w", err)
	}
	inventory.Fingerprint = fmt.Sprintf("%x", sha256.Sum256(data))
	return inventory, nil
}

func (inv *pluginInventory) warn(path, code, action string) {
	inv.Diagnostics = append(inv.Diagnostics, schemaDiagnosticRecord{Path: path, Code: "plugin_" + code, Severity: "warning", Message: "Plugin discovery: " + strings.ReplaceAll(code, "_", " "), ManualAction: action})
}

func (inv *pluginInventory) addProvider(p *infrastructurePlugin.InstalledMetadata, catalog *catalogResponse) {
	provider := inventoryProvider{Provider: p.Name, Version: p.Version, Enabled: p.Enabled, Status: p.Status, Capabilities: map[string]inventoryCapability{}}
	if p.Metadata != nil {
		provider.Protocol = p.Metadata.Protocol
		provider.Versions = p.Metadata.WorkflowVersions
		for key := range p.Metadata.Capabilities {
			if !slices.Contains(p.Capabilities, key) {
				inv.warn("plugins."+p.Name, "undeclared_capability", "Declare only capabilities implemented by this plugin.")
				break
			}
		}
	}
	for _, key := range p.Capabilities {
		capability := projectCapability(p, key, catalog)
		provider.Capabilities[key] = capability
		switch capability.Status {
		case "available", "empty", "not_applicable", "disabled":
		default:
			inv.warn("plugins."+p.Name+"."+key, capability.Status, "Check installation and checksums, or supply a compatible public descriptor. Preserve existing YAML.")
		}
	}
	inv.Providers = append(inv.Providers, provider)
}

func projectCapability(p *infrastructurePlugin.InstalledMetadata, key string, catalog *catalogResponse) inventoryCapability {
	meta := p.Metadata
	switch {
	case p.Status != "loaded":
		return inventoryCapability{Status: p.Status}
	case key == pluginmodel.CapabilityEvents || key == pluginmodel.CapabilityDelegation:
		return inventoryCapability{Status: "not_applicable"}
	case p.Invalid:
		return inventoryCapability{Status: "metadata_invalid"}
	case meta == nil:
		return inventoryCapability{Status: "metadata_missing"}
	case meta.Protocol != 1:
		return inventoryCapability{Status: "unsupported_protocol"}
	case catalog.Core == nil || !slices.Contains(meta.WorkflowVersions, catalog.SchemaVersion):
		return inventoryCapability{Status: "schema_incompatible"}
	case meta.Capabilities[key] == nil:
		return inventoryCapability{Status: "metadata_missing"}
	}
	forms, err := meta.Forms(key)
	if err != nil {
		return inventoryCapability{Status: "metadata_invalid"}
	}
	if len(forms) == 0 {
		return inventoryCapability{Status: "empty"}
	}
	result := inventoryCapability{Status: "available"}
	for i := range forms {
		f := inventoryForm{AuthoringForm: forms[i]}
		f.Name = p.Name + "." + f.Name
		if key == pluginmodel.CapabilityStepTypes {
			step := pluginCatalogStep(f.Name, true)
			step.Description = f.Description
			step.InputField = "config"
			step.Templates = []string{}
			f.Step = &step
		}
		result.Forms = append(result.Forms, f)
	}
	slices.SortFunc(result.Forms, func(a, b inventoryForm) int { return strings.Compare(a.Name, b.Name) })
	return result
}
