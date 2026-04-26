// Package config manages the on-disk, non-secret configuration file for dfseo.
//
// The file lives at $XDG_CONFIG_HOME/dfseo/config.json (or ~/.config/dfseo/config.json
// when XDG is unset). It holds references — never secrets — per FR-007 / FR-019 / FR-048.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
)

// Permission choices: dir 0700 / file 0600 because the file sits next to
// secret-adjacent state (cache, request log) and users may later point us at
// secret-bearing overlays — lock it down like an ssh key from day one.
const (
	dirPerm  fs.FileMode = 0o700
	filePerm fs.FileMode = 0o600
)

// CurrentVersion is the schema version written to new configs.
const CurrentVersion = 1

// Env constants match FR-048 wording.
const (
	EnvLive    = "live"
	EnvSandbox = "sandbox"
)

// Cache holds the cache-related subset of the config.
type Cache struct {
	DefaultTTL string `json:"default_ttl"`
}

// Config is the on-disk shape. New fields must remain backward compatible.
type Config struct {
	Version                int    `json:"version"`
	KeychainRef            string `json:"keychain_ref"`
	CredentialsRefEmailKey string `json:"credentials_ref_email_key"`
	CredentialsRefPassKey  string `json:"credentials_ref_pass_key"`
	DefaultEnv             string `json:"default_env"`
	Cache                  Cache  `json:"cache"`
}

// Default returns a Config populated with FR-007 / FR-048 defaults.
// Pure function; no IO. Callers layer on-disk values via Load.
func Default() *Config {
	return &Config{
		Version:                CurrentVersion,
		KeychainRef:            "dfseo",
		CredentialsRefEmailKey: "login",
		CredentialsRefPassKey:  "password",
		DefaultEnv:             EnvLive,
		Cache:                  Cache{DefaultTTL: "24h"},
	}
}

// Dir returns the resolved config directory, creating it with 0700 if missing.
// Per PRD A6, if $HOME is unset or unwritable we fall back to ./dfseo-state/.
func Dir() (string, error) {
	dir := resolveDir()

	if err := os.MkdirAll(dir, dirPerm); err != nil {
		// Primary location unwritable: fall back to CWD-local per A6.
		fallback := "dfseo-state"
		if ferr := os.MkdirAll(fallback, dirPerm); ferr != nil {
			return "", errs.NewFS(fmt.Sprintf("cannot create config dir %q or fallback %q: %v", dir, fallback, err))
		}
		return fallback, nil
	}
	return dir, nil
}

// resolveDir picks XDG_CONFIG_HOME/dfseo, else $HOME/.config/dfseo.
// Returns "dfseo-state" when no parent can be resolved (A6).
func resolveDir() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "dfseo")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "dfseo-state"
	}
	return filepath.Join(home, ".config", "dfseo")
}

// Path returns the absolute config file path, ensuring the parent dir exists.
func Path() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// TaskDir returns the resolved task-records directory (FR-025), creating it
// with 0700 if missing. Layout matches the cache-dir helper: <config>/tasks/.
// On primary-location failure, mirrors Dir's CWD-fallback so the CLI degrades
// gracefully on read-only home dirs.
func TaskDir() (string, error) {
	cfgDir, err := Dir()
	if err != nil {
		return "", err
	}
	tasks := filepath.Join(cfgDir, "tasks")
	if err := os.MkdirAll(tasks, dirPerm); err != nil {
		return "", errs.NewFS(fmt.Sprintf("cannot create tasks dir %q: %v", tasks, err))
	}
	return tasks, nil
}

// Load reads the config file, applying defaults for any missing fields. A missing
// file is NOT an error — it represents the pre-init state and returns a fresh Default().
func Load() (*Config, error) {
	cfg := Default()

	path, err := Path()
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// No file yet — return defaults so callers can operate pre-init.
			return cfg, nil
		}
		return nil, errs.NewFS(fmt.Sprintf("read config %q: %v", path, err))
	}

	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, errs.NewFS(fmt.Sprintf("parse config %q: %v", path, err))
	}

	applyDefaults(cfg)
	return cfg, nil
}

// applyDefaults fills in any empty fields with Default() values. Idempotent.
func applyDefaults(cfg *Config) {
	def := Default()
	if cfg.Version == 0 {
		cfg.Version = def.Version
	}
	if cfg.KeychainRef == "" {
		cfg.KeychainRef = def.KeychainRef
	}
	if cfg.CredentialsRefEmailKey == "" {
		cfg.CredentialsRefEmailKey = def.CredentialsRefEmailKey
	}
	if cfg.CredentialsRefPassKey == "" {
		cfg.CredentialsRefPassKey = def.CredentialsRefPassKey
	}
	if cfg.DefaultEnv == "" {
		cfg.DefaultEnv = def.DefaultEnv
	}
	if cfg.Cache.DefaultTTL == "" {
		cfg.Cache.DefaultTTL = def.Cache.DefaultTTL
	}
}

// Save serializes the config and writes it to disk with 0600 perms. The parent
// directory is created (0700) if missing.
func (c *Config) Save() error {
	path, err := Path()
	if err != nil {
		return err
	}

	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return errs.NewFS(fmt.Sprintf("marshal config: %v", err))
	}

	if err := os.WriteFile(path, data, filePerm); err != nil {
		return errs.NewFS(fmt.Sprintf("write config %q: %v", path, err))
	}
	return nil
}
