package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/auth"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Base URLs per FR-047. No trailing `/v3` — Verify adds the versioned path.
const (
	liveBaseURL    = "https://api.dataforseo.com"
	sandboxBaseURL = "https://sandbox.dataforseo.com"
)

var initCmd = &cobra.Command{
	Use:     "init",
	Aliases: []string{"auth"},
	Short:   "Interactively configure DataForSEO credentials",
	Long: `Prompts for your DataForSEO login email + API password, verifies them
against /v3/appendix/user_data, and stores them in the OS keychain
(Keychain on macOS, Secret Service on Linux, Credential Manager on Windows).

No secrets are written to the filesystem — only a non-secret reference lives in
~/.config/dfseo/config.json. For CI / headless environments, set DFSEO_LOGIN
and DFSEO_PASSWORD environment variables instead.`,
	Example: `  dfseo init            # interactive setup
  dfseo auth            # alias
  dfseo init --sandbox  # verify against sandbox.dataforseo.com`,
	RunE: runInit,
}

func init() {
	rootCmd.AddCommand(initCmd)
}

// runInit implements US-03: prompt → verify → store → persist config.
func runInit(cmd *cobra.Command, _ []string) error {
	stdin := cmd.InOrStdin()
	stdout := cmd.OutOrStdout()
	stderr := cmd.ErrOrStderr()

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	stdinIsTTY := isTerminal(stdin)
	_, envLogin := os.LookupEnv(auth.EnvLogin)
	_, envPass := os.LookupEnv(auth.EnvPassword)
	envCredsSet := envLogin && envPass

	// Non-interactive guard: if we can't prompt AND env creds aren't set, we'd
	// hang forever on a read. Fail fast with a structured NewUsage so callers
	// see a well-formed error instead of a pipe-stall.
	if !stdinIsTTY && !envCredsSet {
		return errs.NewUsage(
			"stdin is not a terminal and env credentials are not set — " +
				"set DFSEO_LOGIN and DFSEO_PASSWORD or run 'dfseo init' in an interactive shell")
	}

	reader := bufio.NewReader(stdin)

	fmt.Fprint(stdout, "DataForSEO login email: ")
	login, err := readLine(reader)
	if err != nil {
		return errs.NewUsage(fmt.Sprintf("read login: %v", err))
	}
	login = strings.TrimSpace(login)
	if login == "" {
		return errs.NewUsage("login email cannot be empty")
	}

	password, err := promptPassword(stdin, stdout, stderr, stdinIsTTY)
	if err != nil {
		return err
	}
	if password == "" {
		return errs.NewUsage("password cannot be empty")
	}

	creds := auth.Credentials{Login: login, Password: password}
	baseURL := pickBaseURL()

	ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
	defer cancel()
	if err := auth.Verify(ctx, creds, baseURL); err != nil {
		return err
	}

	if err := auth.Store(cfg, creds); err != nil {
		return err
	}

	// Persist config only if it doesn't already exist on disk. Save is cheap
	// and idempotent either way — keeps the "first run" path well-defined.
	if err := cfg.Save(); err != nil {
		return err
	}

	fmt.Fprintf(stdout, "dfseo: credentials stored for %s\n", login)
	return nil
}

// pickBaseURL honors the global --sandbox flag; otherwise defaults to live.
// The --live flag alone doesn't do anything here because live is already the
// fallback — it only matters when config.default_env is sandbox (tracked in
// mvp-http).
func pickBaseURL() string {
	if cli.Active.Sandbox {
		return sandboxBaseURL
	}
	return liveBaseURL
}

// promptPassword reads a password with terminal masking when stdin is a TTY;
// otherwise falls back to a plain line read with a warning on stderr.
func promptPassword(in io.Reader, out io.Writer, errOut io.Writer, isTTY bool) (string, error) {
	fmt.Fprint(out, "DataForSEO API password: ")

	if !isTTY {
		fmt.Fprintln(errOut, "warning: not a terminal; password will not be masked")
		line, err := readLine(bufio.NewReader(in))
		if err != nil {
			return "", errs.NewUsage(fmt.Sprintf("read password: %v", err))
		}
		return strings.TrimSpace(line), nil
	}

	fd := fdFromReader(in)
	if fd < 0 {
		// Reader isn't backed by a file descriptor — treat as non-TTY.
		fmt.Fprintln(errOut, "warning: cannot access terminal; password will not be masked")
		line, err := readLine(bufio.NewReader(in))
		if err != nil {
			return "", errs.NewUsage(fmt.Sprintf("read password: %v", err))
		}
		return strings.TrimSpace(line), nil
	}

	pwBytes, err := term.ReadPassword(fd)
	// Always emit a newline so the next line isn't glued to the prompt.
	fmt.Fprintln(out)
	if err != nil {
		return "", errs.NewUsage(fmt.Sprintf("read password: %v", err))
	}
	return strings.TrimSpace(string(pwBytes)), nil
}

// readLine reads a single line (stripping trailing newlines). EOF without any
// content returns "" and io.EOF; partial lines at EOF are returned without error.
func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	if line == "" && err == io.EOF {
		return "", io.EOF
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// isTerminal reports whether the reader is an interactive terminal. Works for
// *os.File; anything else (pipes, buffers) is treated as non-TTY.
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

// fdFromReader returns the file descriptor behind r, or -1 if not available.
func fdFromReader(r io.Reader) int {
	if f, ok := r.(*os.File); ok {
		return int(f.Fd())
	}
	return -1
}
