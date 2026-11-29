package config

import (
	"os"
	"strings"
)

// Supported update mechanism values.
const (
	UpdateMechanismBuiltIn = "BuiltIn"
	UpdateMechanismDocker  = "Docker"
)

// DetectContainerEnv reports whether environ or standard container marker files
// indicate the process is running inside a container runtime.
func DetectContainerEnv(environ []string) bool {
	for _, entry := range environ {
		key, value, found := strings.Cut(entry, "=")
		if !found || value == "" {
			continue
		}
		if key == "IN_DOCKER" || key == "CONTAINER" || key == "container" {
			return true
		}
	}
	for _, path := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	return false
}

// IsContainerized detects Docker, Podman, environment flags, and configured mode.
func IsContainerized(updateMechanism string) bool {
	return strings.EqualFold(updateMechanism, UpdateMechanismDocker) || DetectContainerEnv(os.Environ())
}

// EffectiveUpdateMechanism returns the runtime update mechanism ("Docker" or "BuiltIn").
// Detected container runtimes always resolve to "Docker"; otherwise configured "Docker"
// acts as a fallback for undetected container runtimes.
func EffectiveUpdateMechanism(updateMechanism string) string {
	if IsContainerized(updateMechanism) {
		return UpdateMechanismDocker
	}
	return UpdateMechanismBuiltIn
}

func (c *Config) applyUpdatePolicy(detectedContainer bool) {
	if detectedContainer || strings.EqualFold(c.UpdateMechanism, UpdateMechanismDocker) {
		c.UpdateMechanism = UpdateMechanismDocker
	} else {
		c.UpdateMechanism = UpdateMechanismBuiltIn
	}
	if c.UpdateMechanism != UpdateMechanismBuiltIn {
		c.UpdateAutomatically = false
	}
}

// EffectiveUpdateConfig returns a copy of c with UpdateMechanism and
// UpdateAutomatically resolved for the current runtime environment.
func (c Config) EffectiveUpdateConfig() Config {
	c.applyUpdatePolicy(DetectContainerEnv(os.Environ()))
	return c
}
