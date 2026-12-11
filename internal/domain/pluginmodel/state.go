package pluginmodel

// PluginChecksum records the digest established by install or explicit verification.
type PluginChecksum struct {
	Hash string `json:"hash"`
	At   int64  `json:"at"`
}

type PluginState struct {
	Enabled    bool           `json:"enabled"`
	Config     map[string]any `json:"config,omitempty"`
	DisabledAt int64          `json:"disabled_at,omitempty"`
	SourceData map[string]any `json:"source_data,omitempty"`
	Checksum   string         `json:"checksum,omitempty"`
	ChecksumAt int64          `json:"checksum_at,omitempty"`
	// Checksum and ChecksumAt above remain readable by older versions.
	// LegacyChecksum retains a digest recorded before installation paths were tracked.
	LegacyChecksum        *PluginChecksum           `json:"legacy_checksum,omitempty"`
	InstallationChecksums map[string]PluginChecksum `json:"installation_checksums,omitempty"`
}

func NewPluginState() *PluginState {
	return &PluginState{
		Enabled: true,
		Config:  make(map[string]any),
	}
}
