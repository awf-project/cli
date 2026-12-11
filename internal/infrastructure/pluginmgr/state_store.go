package pluginmgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/awf-project/cli/internal/domain/pluginmodel"
)

const pluginsFileName = "plugins.json"

// ErrInstallationChecksumMissing reports that another copy of this plugin is
// enrolled but the selected installation has no trusted checksum.
var ErrInstallationChecksumMissing = errors.New("no checksum registered for this plugin installation")

// PluginStateDirectory selects the shared plugin state directory for a storage root.
// Older versions of plugin verify wrote plugins.json directly in the storage root.
func PluginStateDirectory(storageRoot string) string {
	canonical := filepath.Join(storageRoot, "plugins")
	if _, err := os.Lstat(filepath.Join(canonical, pluginsFileName)); os.IsNotExist(err) {
		if _, legacyErr := os.Lstat(filepath.Join(storageRoot, pluginsFileName)); !os.IsNotExist(legacyErr) {
			return storageRoot
		}
	}
	return canonical
}

// JSONPluginStateStore persists plugin states to a JSON file.
// Implements ports.PluginStateStore interface.
type JSONPluginStateStore struct {
	mu       sync.RWMutex
	basePath string                              // Directory containing plugins.json
	states   map[string]*pluginmodel.PluginState // plugin name -> state
}

// NewJSONPluginStateStore creates a new JSONPluginStateStore.
func NewJSONPluginStateStore(basePath string) *JSONPluginStateStore {
	return &JSONPluginStateStore{
		basePath: basePath,
		states:   make(map[string]*pluginmodel.PluginState),
	}
}

// LockPluginInstallState serializes install finalizers across the load/modify/save
// sequence. The containing directory stays in place when Save replaces the file.
func LockPluginInstallState(ctx context.Context, stateDir string) (*os.File, error) {
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return nil, fmt.Errorf("create plugin state directory: %w", err)
	}
	path, err := pluginStateWritePath(filepath.Join(stateDir, pluginsFileName))
	if err != nil {
		return nil, err
	}
	return acquireInstallDirectoryLock(ctx, filepath.Dir(path))
}

// Resolve a file symlink before both locking and atomic replacement so saving
// through an alias updates the shared file and preserves the link itself.
func pluginStateWritePath(path string) (string, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return filepath.EvalSymlinks(path)
	}
	return path, nil
}

// Save persists all plugin states to storage with atomic write.
func (s *JSONPluginStateStore) Save(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("save: %w", err)
	}

	s.mu.RLock()
	snapshot := make(map[string]pluginmodel.PluginState, len(s.states))
	for k, v := range s.states {
		snapshot[k] = clonePluginState(v)
	}
	s.mu.RUnlock()

	if err := os.MkdirAll(s.basePath, 0o750); err != nil {
		return fmt.Errorf("create directory: %w", err)
	}

	finalPath, err := pluginStateWritePath(s.filePath())
	if err != nil {
		return fmt.Errorf("resolve plugin state file: %w", err)
	}
	tmpPath := fmt.Sprintf("%s.%d.%d.tmp", finalPath, os.Getpid(), time.Now().UnixNano())

	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open temp file: %w", err)
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // G115: file descriptors are within int range on all supported platforms
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("lock file: %w", err)
	}

	if _, err := f.Write(data); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:gosec // G115: file descriptors are within int range on all supported platforms
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp file: %w", err)
	}

	if err := f.Sync(); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:gosec // G115: file descriptors are within int range on all supported platforms
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync temp file: %w", err)
	}

	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:gosec // G115: file descriptors are within int range on all supported platforms
	_ = f.Close()

	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("rename to final: %w", err)
	}
	return nil
}

// Load reads plugin states from storage.
func (s *JSONPluginStateStore) Load(ctx context.Context) error {
	return s.load(ctx, false)
}

// LoadForRuntime requires a valid state object when a state file is present.
// A missing file still permits the first run with an empty state store.
func (s *JSONPluginStateStore) LoadForRuntime(ctx context.Context) error {
	return s.load(ctx, true)
}

func (s *JSONPluginStateStore) load(ctx context.Context, strict bool) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("load: %w", err)
	}

	filePath := s.filePath()

	loadedStates := make(map[string]*pluginmodel.PluginState)
	data, err := os.ReadFile(filePath)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("read state file: %w", err)
		}
		// An existing dangling symlink represents an inaccessible state file.
		if strict {
			if _, linkErr := os.Lstat(filePath); !os.IsNotExist(linkErr) {
				return fmt.Errorf("read state file: %w", err)
			}
		}
	} else if strict || len(data) != 0 {
		if decodeErr := json.Unmarshal(data, &loadedStates); decodeErr != nil {
			return fmt.Errorf("unmarshal state: %w", decodeErr)
		}
		if loadedStates == nil {
			if strict {
				return errors.New("plugin state must contain a JSON object")
			}
			loadedStates = make(map[string]*pluginmodel.PluginState)
		}
		for _, state := range loadedStates {
			if state == nil {
				return errors.New("plugin state entry must contain a JSON object")
			}
		}
	}

	s.mu.Lock()
	s.states = loadedStates
	s.mu.Unlock()

	return nil
}

// SetEnabled enables or disables a plugin by name.
func (s *JSONPluginStateStore) SetEnabled(ctx context.Context, name string, enabled bool) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("set enabled: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	state, exists := s.states[name]
	if !exists {
		state = pluginmodel.NewPluginState()
		s.states[name] = state
	}

	state.Enabled = enabled

	if enabled {
		state.DisabledAt = 0
	} else {
		state.DisabledAt = time.Now().Unix()
	}

	return nil
}

// IsEnabled returns whether a plugin is enabled.
// Returns true for unknown plugins (enabled by default).
func (s *JSONPluginStateStore) IsEnabled(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	state, exists := s.states[name]
	if !exists {
		return true // Default: plugins are enabled
	}
	return state.Enabled
}

// GetConfig returns the stored configuration for a plugin.
// Returns nil if plugin has no stored configuration.
func (s *JSONPluginStateStore) GetConfig(name string) map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()

	state, exists := s.states[name]
	if !exists {
		return nil
	}
	return state.Config
}

// SetConfig stores configuration for a plugin.
func (s *JSONPluginStateStore) SetConfig(ctx context.Context, name string, config map[string]any) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("set config: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	state, exists := s.states[name]
	if !exists {
		state = pluginmodel.NewPluginState()
		s.states[name] = state
	}

	state.Config = config

	return nil
}

// GetState returns the full state for a plugin, or nil if not found.
func (s *JSONPluginStateStore) GetState(name string) *pluginmodel.PluginState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	state := s.states[name]
	if state == nil {
		return nil
	}
	copied := clonePluginState(state)
	return &copied
}

func clonePluginState(state *pluginmodel.PluginState) pluginmodel.PluginState {
	copied := *state
	copied.Config = maps.Clone(state.Config)
	copied.SourceData = maps.Clone(state.SourceData)
	copied.InstallationChecksums = maps.Clone(state.InstallationChecksums)
	if state.LegacyChecksum != nil {
		legacy := *state.LegacyChecksum
		copied.LegacyChecksum = &legacy
	}
	return copied
}

// ListDisabled returns names of all explicitly disabled plugins.
func (s *JSONPluginStateStore) ListDisabled() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var disabled []string
	for name, state := range s.states {
		if !state.Enabled {
			disabled = append(disabled, name)
		}
	}
	return disabled
}

// BasePath returns the storage directory path.
func (s *JSONPluginStateStore) BasePath() string {
	return s.basePath
}

// filePath returns the full path to the plugins.json file.
func (s *JSONPluginStateStore) filePath() string {
	return filepath.Join(s.basePath, pluginsFileName)
}

// SetSourceData stores source metadata for a plugin.
func (s *JSONPluginStateStore) SetSourceData(ctx context.Context, name string, data map[string]any) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("set source data: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	state, exists := s.states[name]
	if !exists {
		state = pluginmodel.NewPluginState()
		s.states[name] = state
	}

	state.SourceData = data

	return nil
}

// GetSourceData returns the stored source metadata for a plugin.
// Returns nil if plugin has no stored source data.
func (s *JSONPluginStateStore) GetSourceData(name string) map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()

	state, exists := s.states[name]
	if !exists {
		return nil
	}
	return state.SourceData
}

// SetChecksum stores the hex-encoded SHA-256 hash and current Unix timestamp for a plugin.
// Returns an error if the plugin is not yet registered in the state store.
func (s *JSONPluginStateStore) SetChecksum(pluginName, hexHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	state, exists := s.states[pluginName]
	if !exists {
		return fmt.Errorf("set checksum: plugin %q not found", pluginName)
	}

	state.Checksum = hexHash
	state.ChecksumAt = time.Now().Unix()
	if hexHash == "" {
		state.LegacyChecksum = nil
	} else if len(state.InstallationChecksums) != 0 {
		state.LegacyChecksum = &pluginmodel.PluginChecksum{Hash: hexHash, At: state.ChecksumAt}
	}

	return nil
}

// GetChecksum returns the stored checksum and its timestamp for a plugin.
// Returns ("", 0, false) if the plugin is unknown or has no checksum stored.
func (s *JSONPluginStateStore) GetChecksum(pluginName string) (hexHash string, checksumAt int64, exists bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	state, ok := s.states[pluginName]
	if !ok || state.Checksum == "" {
		return "", 0, false
	}

	return state.Checksum, state.ChecksumAt, true
}

// installationChecksumPath identifies an installation slot under its discovery
// root. Resolve aliases of the root while keeping both replaceable components
// (plugin directory and executable) stable across updates and removal.
func installationChecksumPath(binaryPath string) (string, error) {
	if binaryPath == "" {
		return "", errors.New("plugin binary path is required")
	}
	absolute, err := filepath.Abs(binaryPath)
	if err != nil {
		return "", fmt.Errorf("resolve plugin binary path: %w", err)
	}
	directory := filepath.Dir(absolute)
	root, err := filepath.EvalSymlinks(filepath.Dir(directory))
	if err != nil {
		return "", fmt.Errorf("resolve plugin discovery root: %w", err)
	}
	return filepath.Join(root, filepath.Base(directory), filepath.Base(absolute)), nil
}

// SetInstallationChecksum records the checksum established for a specific
// installation and updates the name-only view used by older readers.
func (s *JSONPluginStateStore) SetInstallationChecksum(pluginName, binaryPath, hexHash string) error {
	if hexHash == "" {
		return errors.New("installation checksum is required")
	}
	path, err := installationChecksumPath(binaryPath)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[pluginName]
	if state == nil {
		state = pluginmodel.NewPluginState()
		s.states[pluginName] = state
	}
	if len(state.InstallationChecksums) == 0 {
		if state.Checksum != "" {
			state.LegacyChecksum = &pluginmodel.PluginChecksum{Hash: state.Checksum, At: state.ChecksumAt}
		}
		state.InstallationChecksums = make(map[string]pluginmodel.PluginChecksum)
	}
	state.Checksum = hexHash
	state.ChecksumAt = time.Now().Unix()
	state.InstallationChecksums[path] = pluginmodel.PluginChecksum{Hash: hexHash, At: state.ChecksumAt}
	return nil
}

// GetInstallationChecksum selects the expected checksum for the binary.
// Historical name-only state continues to require its previously trusted hash.
func (s *JSONPluginStateStore) GetInstallationChecksum(pluginName, binaryPath string) (hexHash string, found bool, lookupErr error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	state := s.states[pluginName]
	if state == nil {
		return "", false, nil
	}
	if len(state.InstallationChecksums) == 0 {
		return state.Checksum, state.Checksum != "", nil
	}
	path, err := installationChecksumPath(binaryPath)
	if err != nil {
		return "", false, err
	}
	if pin, ok := state.InstallationChecksums[path]; ok {
		if pin.Hash == "" {
			return "", false, ErrInstallationChecksumMissing
		}
		return pin.Hash, true, nil
	}
	if state.LegacyChecksum != nil && state.LegacyChecksum.Hash != "" {
		return state.LegacyChecksum.Hash, true, nil
	}
	return "", false, ErrInstallationChecksumMissing
}

// RemoveInstallationState forgets one installation. Unrelated copies and
// their shared plugin settings survive a removal of a single enrolled path.
func (s *JSONPluginStateStore) RemoveInstallationState(ctx context.Context, pluginName, binaryPath string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("remove plugin installation state: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[pluginName]
	if state == nil || len(state.InstallationChecksums) == 0 {
		delete(s.states, pluginName)
		return nil
	}
	path, err := installationChecksumPath(binaryPath)
	if err != nil {
		return err
	}
	if _, ok := state.InstallationChecksums[path]; !ok {
		return nil
	}
	delete(state.InstallationChecksums, path)
	if len(state.InstallationChecksums) == 0 {
		if state.LegacyChecksum == nil {
			delete(s.states, pluginName)
		} else {
			state.Checksum, state.ChecksumAt = state.LegacyChecksum.Hash, state.LegacyChecksum.At
			state.LegacyChecksum = nil
		}
		return nil
	}
	// Preserve a deterministic name-only view when two installations were
	// verified within the same second.
	var latest pluginmodel.PluginChecksum
	var latestPath string
	for installation, pin := range state.InstallationChecksums {
		if pin.At > latest.At || pin.At == latest.At && installation > latestPath {
			latest, latestPath = pin, installation
		}
	}
	state.Checksum, state.ChecksumAt = latest.Hash, latest.At
	return nil
}

// RemoveState removes all state entries for a plugin name.
func (s *JSONPluginStateStore) RemoveState(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("remove state: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.states, name)

	return nil
}
