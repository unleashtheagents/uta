package declarative

import (
	"github.com/unleashtheagents/uta/internal/config"
)

// ACPDescriptorConfig holds the normalized runtime fields extracted from a
// `kind: acp` ProviderDescriptor.
type ACPDescriptorConfig struct {
	Name          string
	Notes         string
	Binary        string
	Args          []string
	MCPConfigArgv []string
	Env           map[string]string
	Mode          string
	DetectArgs    []string
	VersionRegex  string
	Capabilities  []string
}

// LoadDescriptor loads and validates a YAML provider descriptor from disk.
func LoadDescriptor(path string) (*config.ProviderDescriptor, error) {
	return config.LoadProviderDescriptor(path)
}

// ACPConfig maps a `kind: acp` descriptor onto ACPDescriptorConfig.
func ACPConfig(desc *config.ProviderDescriptor) ACPDescriptorConfig {
	if desc == nil {
		return ACPDescriptorConfig{}
	}
	vRegex := desc.Detect.VersionRegex
	if vRegex == "" {
		vRegex = `(\d+\.\d+(?:\.\d+)?)`
	}
	return ACPDescriptorConfig{
		Name:          desc.Name,
		Notes:         desc.Notes,
		Binary:        desc.Binary,
		Args:          append([]string(nil), desc.ACPArgs()...),
		MCPConfigArgv: append([]string(nil), desc.Invocation.MCPConfigArgv...),
		Env:           desc.ACPEnv(),
		Mode:          desc.Mode,
		DetectArgs:    append([]string(nil), desc.Detect.Args...),
		VersionRegex:  vRegex,
		Capabilities:  append([]string(nil), desc.Capabilities...),
	}
}
