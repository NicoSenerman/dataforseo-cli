// Package auth manages DataForSEO credentials: loading from env/keychain,
// storing to the OS keychain, and verifying against the DataForSEO API.
//
// Precedence (FR-008): env DFSEO_LOGIN + DFSEO_PASSWORD > OS keychain.
// Config is always passed in — auth never loads it itself, keeping tests simple.
package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
	"github.com/zalando/go-keyring"
)

// Env var names consumed by Load (FR-008).
const (
	EnvLogin    = "DFSEO_LOGIN"
	EnvPassword = "DFSEO_PASSWORD"
)

// Source identifies where a Credentials instance came from. Useful for
// `dfseo auth status` later (FR-009, deferred).
type Source string

const (
	SourceEnv      Source = "env"
	SourceKeychain Source = "keychain"
	SourceNone     Source = "none"
)

// Credentials is the DataForSEO Basic-auth pair.
//
// This is a type alias for httpclient.Credentials so the shared transport can
// call SetBasicAuth without creating an import cycle. Callers should continue
// to use auth.Credentials — the alias preserves every existing literal
// construction (Credentials{Login, Password}) and struct comparison.
type Credentials = httpclient.Credentials

// Load returns credentials using the FR-008 precedence rule:
//  1. env DFSEO_LOGIN + DFSEO_PASSWORD (both required as a pair)
//  2. OS keychain keys named by cfg.CredentialsRefEmailKey / PassKey under cfg.KeychainRef
//  3. else: return SourceNone + NewAuth(0, ...)
//
// One env var set without the other is a fatal "incomplete creds" error — we
// refuse to silently fall through to the keychain because the user likely meant
// env-only and is missing one half.
func Load(cfg *config.Config) (Credentials, Source, error) {
	envLogin := os.Getenv(EnvLogin)
	envPass := os.Getenv(EnvPassword)

	switch {
	case envLogin != "" && envPass != "":
		return Credentials{Login: envLogin, Password: envPass}, SourceEnv, nil
	case envLogin != "" || envPass != "":
		return Credentials{}, SourceNone, errs.NewAuth(0,
			fmt.Sprintf("incomplete env credentials: both %s and %s must be set", EnvLogin, EnvPassword))
	}

	login, loginErr := keyring.Get(cfg.KeychainRef, cfg.CredentialsRefEmailKey)
	pass, passErr := keyring.Get(cfg.KeychainRef, cfg.CredentialsRefPassKey)

	if isKeyringMissing(loginErr) && isKeyringMissing(passErr) {
		return Credentials{}, SourceNone, errs.NewAuth(0,
			"no credentials configured — run 'dfseo init'")
	}
	if loginErr != nil {
		return Credentials{}, SourceNone, keychainErr("read login", loginErr)
	}
	if passErr != nil {
		return Credentials{}, SourceNone, keychainErr("read password", passErr)
	}

	return Credentials{Login: login, Password: pass}, SourceKeychain, nil
}

// Store persists creds to the OS keychain under cfg.KeychainRef. No config
// mutation happens here — the caller is responsible for cfg.Save() if needed.
func Store(cfg *config.Config, creds Credentials) error {
	if creds.Login == "" || creds.Password == "" {
		return errs.NewAuth(0, "refusing to store empty credentials")
	}
	if err := keyring.Set(cfg.KeychainRef, cfg.CredentialsRefEmailKey, creds.Login); err != nil {
		return keychainErr("store login", err)
	}
	if err := keyring.Set(cfg.KeychainRef, cfg.CredentialsRefPassKey, creds.Password); err != nil {
		return keychainErr("store password", err)
	}
	return nil
}

// Clear removes both credential entries from the OS keychain. Missing entries
// are treated as a no-op (idempotent, safe to call from future `dfseo logout`).
func Clear(cfg *config.Config) error {
	if err := keyring.Delete(cfg.KeychainRef, cfg.CredentialsRefEmailKey); err != nil && !isKeyringMissing(err) {
		return keychainErr("delete login", err)
	}
	if err := keyring.Delete(cfg.KeychainRef, cfg.CredentialsRefPassKey); err != nil && !isKeyringMissing(err) {
		return keychainErr("delete password", err)
	}
	return nil
}

// Verify issues a GET /v3/appendix/user_data against baseURL using HTTP Basic
// auth. Returns nil on 2xx; NewAuth on 401/403; NewAPI on other non-2xx;
// NewNetwork on transport errors.
//
// The baseURL is expected to be a host root (e.g. "https://api.dataforseo.com"
// or an httptest.Server URL) — this function takes care of appending /v3/.
// Internally it uses the shared httpclient so redaction, retry, and timeout
// semantics match production request flow. Retries are disabled because
// Verify runs interactively during `dfseo init` and users expect a fast
// "bad password" signal, not three rounds of backoff.
func Verify(ctx context.Context, creds Credentials, baseURL string) error {
	trimmed := strings.TrimRight(baseURL, "/")
	full := trimmed + "/v3/"
	c, err := httpclient.New(httpclient.Options{
		BaseURL:    full,
		Creds:      creds,
		MaxRetries: 1, // interactive — fail fast
	})
	if err != nil {
		return err
	}
	_, _, err = c.Get(ctx, "appendix/user_data", nil)
	return err
}

// isKeyringMissing reports whether err means "no entry found" (as opposed to
// a daemon failure). go-keyring exposes this via errors.Is(err, keyring.ErrNotFound).
func isKeyringMissing(err error) bool {
	return errors.Is(err, keyring.ErrNotFound)
}

// keychainErr wraps a keyring error as NewAuth with a headless-Linux hint (R3).
func keychainErr(op string, err error) *errs.Error {
	msg := fmt.Sprintf("keychain %s: %v", op, err)
	e := errs.NewAuth(0, msg)
	// Override the default hint: the user's issue is not a bad password but an
	// unavailable secret service.
	e.Hint = "OS keychain unavailable (common on headless Linux). Set DFSEO_LOGIN and DFSEO_PASSWORD environment variables instead."
	return e
}
