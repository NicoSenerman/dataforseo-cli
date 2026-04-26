package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// withIsolatedHome redirects XDG_CONFIG_HOME and HOME to t.TempDir() so tests
// never touch the real user config. Returns the resolved config dir.
func withIsolatedHome(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)
	return filepath.Join(tmp, "dfseo")
}

func TestDefaultShape(t *testing.T) {
	c := Default()
	if c.Version != CurrentVersion {
		t.Errorf("version = %d, want %d", c.Version, CurrentVersion)
	}
	if c.KeychainRef != "dfseo" {
		t.Errorf("keychain_ref = %q, want dfseo", c.KeychainRef)
	}
	if c.CredentialsRefEmailKey != "login" {
		t.Errorf("email key = %q, want login", c.CredentialsRefEmailKey)
	}
	if c.CredentialsRefPassKey != "password" {
		t.Errorf("pass key = %q, want password", c.CredentialsRefPassKey)
	}
	if c.DefaultEnv != EnvLive {
		t.Errorf("default_env = %q, want %s", c.DefaultEnv, EnvLive)
	}
	if c.Cache.DefaultTTL != "24h" {
		t.Errorf("cache.default_ttl = %q, want 24h", c.Cache.DefaultTTL)
	}
}

func TestLoadReturnsDefaultsWhenFileMissing(t *testing.T) {
	withIsolatedHome(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.KeychainRef != "dfseo" || cfg.DefaultEnv != EnvLive {
		t.Errorf("defaults not applied: %+v", cfg)
	}
}

func TestSaveThenLoadRoundtrip(t *testing.T) {
	withIsolatedHome(t)
	cfg := Default()
	cfg.DefaultEnv = EnvSandbox
	if err := cfg.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	path, err := Path()
	if err != nil {
		t.Fatalf("Path: %v", err)
	}

	// File perms: 0600.
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("file perm = %o, want 0600", fi.Mode().Perm())
	}

	loaded, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.DefaultEnv != EnvSandbox {
		t.Errorf("roundtrip default_env = %q, want %s", loaded.DefaultEnv, EnvSandbox)
	}
}

func TestSavedFileContainsNoSecretFields(t *testing.T) {
	withIsolatedHome(t)
	if err := Default().Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	path, _ := Path()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	// A little paranoid — fail if anything that smells like a secret sneaks in.
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, k := range []string{"password", "api_password", "secret", "token", "login_email"} {
		if _, ok := m[k]; ok {
			t.Errorf("config contains banned key %q — secrets must stay in the keychain", k)
		}
	}
}

func TestDirCreatesWithCorrectPerms(t *testing.T) {
	expected := withIsolatedHome(t)
	dir, err := Dir()
	if err != nil {
		t.Fatalf("Dir: %v", err)
	}
	if dir != expected {
		t.Errorf("Dir = %q, want %q", dir, expected)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("dir perm = %o, want 0700", fi.Mode().Perm())
	}
}

func TestLoadAppliesDefaultsToPartialFile(t *testing.T) {
	withIsolatedHome(t)
	path, _ := Path()
	// Write a partial config missing most fields.
	if err := os.WriteFile(path, []byte(`{"default_env":"sandbox"}`), 0o600); err != nil {
		t.Fatalf("write partial: %v", err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DefaultEnv != EnvSandbox {
		t.Errorf("user value lost: default_env=%q", cfg.DefaultEnv)
	}
	if cfg.KeychainRef != "dfseo" {
		t.Errorf("default not applied: keychain_ref=%q", cfg.KeychainRef)
	}
	if cfg.Version != CurrentVersion {
		t.Errorf("default not applied: version=%d", cfg.Version)
	}
}
