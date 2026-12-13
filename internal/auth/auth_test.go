package auth

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/zalando/go-keyring"
)

func clearAuthEnv(t *testing.T) {
	t.Helper()
	t.Setenv(EnvLogin, "")
	t.Setenv(EnvPassword, "")
	t.Setenv(EnvAltLogin, "")
	t.Setenv(EnvAltUsername, "")
	t.Setenv(EnvAltPassword, "")
	t.Setenv(EnvAltAuthBase64, "")
	t.Setenv(EnvSecretsFile, "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

func newTestCfg() *config.Config {
	return config.Default()
}

func TestLoadFromEnv(t *testing.T) {
	keyring.MockInit()
	t.Setenv(EnvLogin, "alice@example.com")
	t.Setenv(EnvPassword, "hunter2")

	creds, src, err := Load(newTestCfg())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if src != SourceEnv {
		t.Errorf("source = %s, want env", src)
	}
	if creds.Login != "alice@example.com" || creds.Password != "hunter2" {
		t.Errorf("creds mismatch: %+v", creds)
	}
}

func TestLoadIncompleteEnvIsFatal(t *testing.T) {
	keyring.MockInit()
	t.Setenv(EnvLogin, "alice@example.com")
	t.Setenv(EnvPassword, "")

	_, src, err := Load(newTestCfg())
	if err == nil {
		t.Fatal("expected error for half-set env vars")
	}
	if src != SourceNone {
		t.Errorf("source = %s, want none", src)
	}
	e, ok := errs.AsDfseoError(err)
	if !ok || e.Kind != errs.KindAuth {
		t.Errorf("expected KindAuth, got %#v", err)
	}
}

func TestLoadFromKeychain(t *testing.T) {
	keyring.MockInit()
	clearAuthEnv(t)

	cfg := newTestCfg()
	if err := Store(cfg, Credentials{Login: "bob@example.com", Password: "s3cret"}); err != nil {
		t.Fatalf("Store: %v", err)
	}

	creds, src, err := Load(cfg)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if src != SourceKeychain {
		t.Errorf("source = %s, want keychain", src)
	}
	if creds.Login != "bob@example.com" || creds.Password != "s3cret" {
		t.Errorf("creds mismatch: %+v", creds)
	}
}

func TestLoadReturnsNoneWhenNothingConfigured(t *testing.T) {
	keyring.MockInit()
	clearAuthEnv(t)

	_, src, err := Load(newTestCfg())
	if err == nil {
		t.Fatal("expected error when no creds configured")
	}
	if src != SourceNone {
		t.Errorf("source = %s, want none", src)
	}
	e, ok := errs.AsDfseoError(err)
	if !ok || e.Kind != errs.KindAuth {
		t.Fatalf("expected KindAuth error, got %v", err)
	}
}

func TestLoadFromDataForSEOAltEnv(t *testing.T) {
	keyring.MockInit()
	clearAuthEnv(t)
	t.Setenv(EnvAltLogin, "alt@example.com")
	t.Setenv(EnvAltPassword, "altpass")

	creds, src, err := Load(newTestCfg())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if src != SourceEnv {
		t.Errorf("source = %s, want env", src)
	}
	if creds.Login != "alt@example.com" || creds.Password != "altpass" {
		t.Errorf("creds mismatch: %+v", creds)
	}
}

func TestLoadFromBase64Env(t *testing.T) {
	keyring.MockInit()
	clearAuthEnv(t)
	t.Setenv(EnvAltAuthBase64, base64.StdEncoding.EncodeToString([]byte("b64user:b64pass")))

	creds, src, err := Load(newTestCfg())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if src != SourceEnv {
		t.Errorf("source = %s, want env", src)
	}
	if creds.Login != "b64user" || creds.Password != "b64pass" {
		t.Errorf("creds mismatch: %+v", creds)
	}
}

func TestLoadFromEnvFileFallback(t *testing.T) {
	keyring.MockInit()
	clearAuthEnv(t)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	envDir := filepath.Join(xdg, "environment.d")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	content := "# comment\nDATAFORSEO_LOGIN=fileuser\nDATAFORSEO_PASSWORD=filepass\n"
	if err := os.WriteFile(filepath.Join(envDir, "pi-secrets.env"), []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	creds, src, err := Load(newTestCfg())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if src != SourceEnvFile {
		t.Errorf("source = %s, want envfile", src)
	}
	if creds.Login != "fileuser" || creds.Password != "filepass" {
		t.Errorf("creds mismatch: %+v", creds)
	}
}

func TestClearIsIdempotent(t *testing.T) {
	keyring.MockInit()
	cfg := newTestCfg()
	// Clear on empty keychain should not error.
	if err := Clear(cfg); err != nil {
		t.Errorf("Clear on empty: %v", err)
	}
	if err := Store(cfg, Credentials{Login: "x", Password: "y"}); err != nil {
		t.Fatalf("Store: %v", err)
	}
	if err := Clear(cfg); err != nil {
		t.Errorf("Clear after store: %v", err)
	}
	if err := Clear(cfg); err != nil {
		t.Errorf("Clear twice: %v", err)
	}
}

func TestVerifySuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "u" || pass != "p" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/v3/appendix/user_data" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status_code":20000}`))
	}))
	defer srv.Close()

	if err := Verify(context.Background(), Credentials{Login: "u", Password: "p"}, srv.URL); err != nil {
		t.Errorf("Verify: %v", err)
	}
}

func TestVerifyReturnsAuthOn401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"status_code":40101,"status_message":"unauthorized"}`))
	}))
	defer srv.Close()

	err := Verify(context.Background(), Credentials{Login: "u", Password: "p"}, srv.URL)
	e, ok := errs.AsDfseoError(err)
	if !ok || e.Kind != errs.KindAuth {
		t.Fatalf("expected KindAuth, got %v", err)
	}
	if e.StatusCode != 40101 {
		t.Errorf("expected status_code 40101 from body, got %d", e.StatusCode)
	}
}

func TestVerifyReturnsAPIOnOtherNon2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	err := Verify(context.Background(), Credentials{Login: "u", Password: "p"}, srv.URL)
	e, ok := errs.AsDfseoError(err)
	if !ok || e.Kind != errs.KindAPI {
		t.Fatalf("expected KindAPI, got %v", err)
	}
}

func TestVerifyReturnsNetworkOnTransportError(t *testing.T) {
	// Intentionally unreachable host; rely on 10s timeout (short circuit via ctx).
	ctx := context.Background()
	err := Verify(ctx, Credentials{Login: "u", Password: "p"}, "http://127.0.0.1:1")
	e, ok := errs.AsDfseoError(err)
	if !ok || e.Kind != errs.KindNetwork {
		t.Fatalf("expected KindNetwork, got %v", err)
	}
}
