package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// Load reads config.xml from the specified path, applies documented defaults,
// layers environment variable overrides on top, and validates the final configuration.
// If the configuration file does not exist, Load creates it with default values
// and permissions locked to POSIX 0600 on Unix systems.
func Load(path string, environ []string) (*Config, error) {
	detectedContainer := DetectContainerEnv(environ)
	prepare := func(cfg *Config) (*Config, error) {
		if err := cfg.ApplyEnv(environ); err != nil {
			return nil, err
		}
		if err := cfg.Validate(); err != nil {
			return nil, err
		}
		cfg.applyUpdatePolicy(detectedContainer)
		return cfg, nil
	}

	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		defaults := NewDefault()
		if detectedContainer {
			defaults.UpdateMechanism = UpdateMechanismDocker
		}
		if err := Save(path, defaults); err != nil {
			return nil, err
		}
		return prepare(defaults.Clone())
	} else if err != nil {
		return nil, fmt.Errorf("failed to inspect config file %s: %w", path, err)
	}

	if err := enforceFilePermissions(path); err != nil {
		return nil, err
	}

	// #nosec G304 -- reads the operator-configured config.xml path
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file %s: %w", path, err)
	}

	cfg, err := ParseXML(data)
	if err != nil {
		return nil, err
	}

	return prepare(cfg)
}

// Save serializes the given Config to XML and writes it to disk with POSIX 0600 permissions.
// If the configuration fails validation, Save returns an error without touching the disk.
func Save(path string, cfg *Config) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("refusing to save invalid configuration: %w", err)
	}
	return save(path, cfg)
}

// SaveAPIKey changes only the stored key, without persisting environment overrides.
// The file may rely on environment overrides to pass effective validation.
func SaveAPIKey(path, key string) error {
	// #nosec G304 -- reads the operator-configured config.xml path
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	cfg, err := ParseXML(data)
	if err != nil {
		return err
	}
	cfg.APIKey = key
	return save(path, cfg)
}

func save(path string, cfg *Config) error {
	data, err := cfg.ToXML()
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create config directory %s: %w", dir, err)
	}

	tmpFile, err := os.CreateTemp(dir, "config.*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temporary config file in %s: %w", dir, err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to write config data to temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close config temp file: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("failed to write config file %s: %w", path, err)
	}
	tmpPath = ""

	return enforceFilePermissions(path)
}

// enforceFilePermissions locks down file permissions to POSIX 0600 on Unix systems.
func enforceFilePermissions(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}

	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("failed to stat config file %s: %w", path, err)
	}

	if info.Mode().Perm() != 0600 {
		if err := os.Chmod(path, 0600); err != nil {
			return fmt.Errorf("failed to enforce 0600 permissions on %s: %w", path, err)
		}
	}

	return nil
}
