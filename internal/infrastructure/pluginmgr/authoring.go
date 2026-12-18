package pluginmgr

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
	"github.com/awf-project/cli/pkg/httpx"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	"github.com/awf-project/cli/pkg/registry"
	"gopkg.in/yaml.v3"
)

// InstalledMetadata contains only public manifest data. Loaded means parsed,
// as in plugin list. No plugin process or configuration is needed.
type InstalledMetadata struct {
	Name         string
	Version      string
	Capabilities []string
	Enabled      bool
	Status       string
	Metadata     *sdk.AuthoringMetadata
	Invalid      bool
}

type MetadataScan struct {
	Plugins  []InstalledMetadata
	Issues   []string
	Disabled []string
}

const maxManifestBytes = 256 << 10

// ScanMetadata follows runtime search precedence and checksum policy without
// initializing plugins. Never forward parser errors (they may quote config).
func ScanMetadata(parent context.Context, dirs []string, storage, host string) (*MetadataScan, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	scan := &MetadataScan{}
	if err := parent.Err(); err != nil {
		return nil, fmt.Errorf("read installed metadata: %w", err)
	}
	store := NewJSONPluginStateStore(PluginStateDirectory(storage))
	if err := store.LoadForRuntime(ctx); err != nil {
		scan.Issues = append(scan.Issues, "state_unavailable")
		return scan, nil
	}
	scan.Disabled = store.ListDisabled()
	manager := NewRPCPluginManager(NewFileSystemLoader(NewManifestParser()))
	manager.SetStateStore(store)
	budget := 4 << 20
	for _, dir := range dirs {
		entries, err := os.ReadDir(filepath.Clean(dir))
		if err != nil && !os.IsNotExist(err) {
			scan.Issues = append(scan.Issues, "directory_unavailable")
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if err := parent.Err(); err != nil {
				return nil, fmt.Errorf("read installed metadata: %w", err)
			}
			if ctx.Err() != nil || budget <= 0 || len(scan.Plugins)+len(scan.Issues) >= 256 {
				scan.Issues = append(scan.Issues, "scan_limit")
				return scan, nil
			}
			path := filepath.Join(dir, entry.Name())
			data, issue := readAuthoringManifest(path)
			if issue != "" {
				scan.Issues = append(scan.Issues, issue)
				continue
			}
			if data == nil {
				continue
			}
			budget -= len(data)
			plugin, problem := manager.inspectManifest(path, data, host, store)
			if problem != "" {
				scan.Issues = append(scan.Issues, problem)
				continue
			}
			scan.Plugins = append(scan.Plugins, *plugin)
		}
	}
	slices.SortStableFunc(scan.Plugins, func(a, b InstalledMetadata) int { return strings.Compare(a.Name, b.Name) })
	return scan, nil
}

func readAuthoringManifest(dir string) (content []byte, issue string) {
	path := filepath.Join(dir, ManifestFileName)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, ""
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxManifestBytes {
		return nil, "manifest_unavailable"
	}
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, "manifest_unavailable"
	}
	defer file.Close()
	data, truncated, err := httpx.ReadBody(file, maxManifestBytes)
	if err != nil || truncated || data == "" {
		return nil, "manifest_invalid"
	}
	return []byte(data), ""
}

func (m *RPCPluginManager) inspectManifest(path string, data []byte, host string, store *JSONPluginStateStore) (plugin *InstalledMetadata, issue string) {
	manifest, err := NewManifestParser().Parse(bytes.NewReader(data))
	if err != nil || len(manifest.Name) > 128 || len(manifest.Capabilities) > 32 {
		return nil, "manifest_invalid"
	}
	for _, capability := range manifest.Capabilities {
		if !isValidCapability(capability) {
			return nil, "unknown_capability"
		}
	}
	info := &pluginmodel.PluginInfo{Path: path, Manifest: manifest, Status: pluginmodel.StatusLoaded}
	if m.loader.ValidatePlugin(info) != nil {
		return nil, "manifest_invalid"
	}
	if _, found := m.plugins[manifest.Name]; found {
		return nil, "duplicate_provider"
	}
	m.plugins[manifest.Name] = info
	result := &InstalledMetadata{Name: manifest.Name, Version: manifest.Version, Capabilities: manifest.Capabilities, Enabled: store.IsEnabled(manifest.Name), Status: "loaded"}
	slices.Sort(result.Capabilities)
	result.Capabilities = slices.Compact(result.Capabilities)
	compatible, err := registry.CheckVersionConstraint(manifest.AWFVersion, host)
	switch {
	case !result.Enabled:
		result.Status = "disabled"
	case err != nil || !compatible:
		result.Status = "incompatible"
	case !m.authoringBinaryAvailable(manifest.Name):
		result.Status = "unavailable"
	default:
		var doc struct {
			Authoring yaml.Node `yaml:"authoring"`
		}
		if yaml.Unmarshal(data, &doc) != nil {
			result.Invalid = true
		} else if doc.Authoring.Kind != 0 {
			if doc.Authoring.Kind != yaml.ScalarNode || doc.Authoring.Tag != "!!str" {
				result.Invalid = true
				return result, ""
			}
			result.Metadata, err = sdk.ParseAuthoringMetadata([]byte(doc.Authoring.Value))
			result.Invalid = err != nil
		}
	}
	return result, ""
}

func (m *RPCPluginManager) authoringBinaryAvailable(name string) bool {
	path, _, err := m.resolvePluginBinary(name)
	if err != nil {
		return false
	}
	stat, err := os.Stat(path)
	if err != nil || !stat.Mode().IsRegular() {
		return false
	}
	_, err = m.verifyChecksum(name, path)
	return err == nil
}
