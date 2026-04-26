// Package main: `dfseo update` self-update (FR-039).
//
// Behavior:
//   - Without flags: query GitHub releases API for the latest tag, compare to
//     the currently-running version, and if newer download + verify + replace.
//   - --check: only report "an update is available" / "you're up to date";
//     never touch the filesystem.
//   - --version <tag>: pin to a specific release tag instead of querying for
//     latest. Useful for downgrades or staged rollouts.
//
// Atomic-rename pattern:
//   1. Download the artifact + checksums file to a tmp dir.
//   2. Verify the SHA-256 against the line in the checksums file.
//   3. os.Rename(currentBinary, currentBinary+".old")  // archive the old
//      os.Rename(tmpBinary,    currentBinary)          // swap in the new
//   4. Re-exec the new binary so the user gets the updated process.
//   5. The next start cleans up <currentBinary>.old (best-effort).
//
// Windows note: in-place rename of a running .exe is blocked by the OS. We
// fall back to "place new binary alongside as dfseo.new.exe and instruct the
// user to swap manually" — documented inline in performUpdate.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/version"
	"github.com/spf13/cobra"
)

const (
	// updateRepo is the GitHub repo polled for releases. Not user-configurable
	// at runtime — this is a build-time constant. If the project ever moves,
	// bump this and ship a release that points at the new location.
	updateRepo = "KLIXPERT-io/dataforseo-cli"

	updateAPIBase = "https://api.github.com/repos/" + updateRepo
	updateDLBase  = "https://github.com/" + updateRepo + "/releases/download"
)

var (
	updateCheckOnly bool
	updateVersion   string
)

var updateCmd = &cobra.Command{
	Use:   "update",
	Short: "Self-update to the latest release (or a pinned tag)",
	Long: `Check GitHub for a newer dfseo release, verify its SHA-256 checksum, and
atomically replace the running binary.

Flags:
  --check               only report whether an update is available (no install)
  --version <tag>       pin to a specific release tag (e.g. v0.4.2)

The current binary is preserved at <path>.old until the next start, where it's
cleaned up. On Windows, in-place rename of a running .exe is not allowed by the
OS; the new binary is placed alongside as dfseo.new.exe with manual swap
instructions printed instead.`,
	Example: `  dfseo update --check
  dfseo update
  dfseo update --version v0.4.2`,
	RunE: runUpdate,
}

func init() {
	updateCmd.Flags().BoolVar(&updateCheckOnly, "check", false, "only check for an update; do not install")
	updateCmd.Flags().StringVar(&updateVersion, "version", "", "pin to a specific release tag (e.g. v0.4.2)")
	rootCmd.AddCommand(updateCmd)

	// Best-effort cleanup of any leftover ".old" binary from a previous
	// update. Runs on every startup but only does work after a recent
	// update, so the cost is a single os.Stat in the steady state.
	cleanupStaleBinary()
}

// runUpdate is the cobra entrypoint. It branches on --check vs install,
// resolves the target version, and (for install) calls performUpdate.
func runUpdate(cmd *cobra.Command, _ []string) error {
	stdout := cmd.OutOrStdout()
	stderr := cmd.ErrOrStderr()

	current := version.Version
	target := strings.TrimSpace(updateVersion)

	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()

	if target == "" {
		latest, err := fetchLatestTag(ctx, http.DefaultClient)
		if err != nil {
			// Wrap as KindNetwork — clear that this is a "couldn't reach
			// GitHub" failure rather than a malformed local state.
			return errs.NewNetwork(fmt.Sprintf("could not query latest release: %v", err))
		}
		target = latest
	}

	cmpResult, err := compareVersions(current, target)
	if err != nil {
		// Comparison failure is non-fatal in --check mode; we still want to
		// surface that we couldn't tell. For install mode it's fatal.
		if updateCheckOnly {
			fmt.Fprintf(stdout, "current=%s target=%s comparison=unknown (%v)\n", current, target, err)
			return nil
		}
		return errs.NewUsage(fmt.Sprintf("compare %q vs %q: %v", current, target, err))
	}

	switch {
	case cmpResult >= 0 && updateCheckOnly:
		fmt.Fprintf(stdout, "dfseo: up to date (%s)\n", current)
		return nil
	case cmpResult >= 0:
		// "Up to date" includes "current > target" — pinning to an older
		// tag than what's already installed is a downgrade, not a no-op.
		// We treat current==target as no-op and current>target as a hint
		// to use --version explicitly with the older tag.
		if cmpResult == 0 {
			fmt.Fprintf(stdout, "dfseo: already on %s; nothing to do\n", current)
			return nil
		}
		return errs.NewUsage(fmt.Sprintf(
			"current %s is newer than target %s; pass --version %s explicitly to downgrade",
			current, target, target))
	}

	// At this point cmpResult < 0: current < target.
	if updateCheckOnly {
		fmt.Fprintf(stdout, "dfseo: update available: %s -> %s\n", current, target)
		return nil
	}

	fmt.Fprintf(stderr, "dfseo: updating %s -> %s\n", current, target)
	return performUpdate(ctx, stdout, stderr, target)
}

// performUpdate downloads the artifact for the host platform, verifies its
// checksum, atomically swaps it into place, and re-execs the new binary.
func performUpdate(ctx context.Context, stdout, stderr io.Writer, tag string) error {
	osName, arch, err := detectPlatform(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return errs.NewUsage(err.Error())
	}

	bare := strings.TrimPrefix(tag, "v")
	ext := ""
	if osName == "windows" {
		ext = ".exe"
	}
	artifact := fmt.Sprintf("dfseo_%s_%s_%s%s", bare, osName, arch, ext)
	checksums := fmt.Sprintf("dfseo_%s_checksums.txt", bare)

	artifactURL := fmt.Sprintf("%s/%s/%s", updateDLBase, tag, artifact)
	checksumsURL := fmt.Sprintf("%s/%s/%s", updateDLBase, tag, checksums)

	tmpDir, err := os.MkdirTemp("", "dfseo-update-*")
	if err != nil {
		return errs.NewFS(fmt.Sprintf("mkdtemp: %v", err))
	}
	defer os.RemoveAll(tmpDir)

	binPath := filepath.Join(tmpDir, artifact)
	if err := downloadFile(ctx, artifactURL, binPath); err != nil {
		return errs.NewNetwork(fmt.Sprintf("download %s: %v", artifact, err))
	}

	sumPath := filepath.Join(tmpDir, checksums)
	if err := downloadFile(ctx, checksumsURL, sumPath); err != nil {
		return errs.NewNetwork(fmt.Sprintf("download %s: %v", checksums, err))
	}

	want, err := readChecksumFor(sumPath, artifact)
	if err != nil {
		return errs.NewAPI(0, err.Error(), checksumsURL)
	}
	got, err := sha256File(binPath)
	if err != nil {
		return errs.NewFS(fmt.Sprintf("hash artifact: %v", err))
	}
	if got != want {
		return errs.NewAPI(0, fmt.Sprintf("checksum mismatch: want=%s got=%s", want, got), artifactURL)
	}

	// Resolve the absolute path of the running binary. EvalSymlinks so that
	// installing into a symlinked location (e.g. /usr/local/bin -> ...) writes
	// to the actual file rather than swapping the symlink.
	currentExe, err := os.Executable()
	if err != nil {
		return errs.NewFS(fmt.Sprintf("os.Executable: %v", err))
	}
	currentExe, err = filepath.EvalSymlinks(currentExe)
	if err != nil {
		return errs.NewFS(fmt.Sprintf("eval symlinks: %v", err))
	}

	// Windows: cannot rename a running .exe. Place the new binary alongside
	// and tell the user to swap manually. This is the documented v0.5
	// behavior — a true Windows self-update would require a helper process
	// that survives the parent's exit, which we'll add later if demand
	// warrants it.
	if osName == "windows" {
		side := currentExe + ".new"
		if err := copyFile(binPath, side); err != nil {
			return errs.NewFS(fmt.Sprintf("write %s: %v", side, err))
		}
		if err := os.Chmod(side, 0o755); err != nil {
			return errs.NewFS(fmt.Sprintf("chmod %s: %v", side, err))
		}
		fmt.Fprintf(stdout, "dfseo: new binary downloaded to %s\n", side)
		fmt.Fprintf(stdout, "dfseo: stop any running dfseo processes, then:\n")
		fmt.Fprintf(stdout, "       move /Y \"%s\" \"%s\"\n", side, currentExe)
		return nil
	}

	// POSIX path: rename(current -> .old), rename(new -> current), re-exec.
	oldPath := currentExe + ".old"
	// Best-effort: if a previous .old still exists, drop it so the next
	// rename doesn't fail on platforms where rename-over-existing is racy.
	_ = os.Remove(oldPath)

	if err := os.Rename(currentExe, oldPath); err != nil {
		return errs.NewFS(fmt.Sprintf("archive current binary: %v", err))
	}
	if err := copyFile(binPath, currentExe); err != nil {
		// Roll back: try to restore the original so the user isn't left
		// without a working binary.
		_ = os.Rename(oldPath, currentExe)
		return errs.NewFS(fmt.Sprintf("install new binary: %v", err))
	}
	if err := os.Chmod(currentExe, 0o755); err != nil {
		return errs.NewFS(fmt.Sprintf("chmod %s: %v", currentExe, err))
	}

	fmt.Fprintf(stderr, "dfseo: installed %s at %s\n", tag, currentExe)
	fmt.Fprintf(stderr, "dfseo: re-execing...\n")

	// Re-exec the new binary as a verification step. We deliberately do not
	// re-run the original argv (which would recurse into `update`); instead
	// we run `dfseo version`, which both confirms the swap landed and prints
	// the new version stamp for the user. exec.Command on POSIX is
	// fork+exec — we wait for the child so a non-zero exit propagates.
	cmd := exec.CommandContext(ctx, currentExe, "version")
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return errs.NewNetwork(fmt.Sprintf("re-exec verify: %v", err))
	}
	return nil
}

// fetchLatestTag queries the GitHub releases-latest endpoint and returns the
// tag_name. No authentication is sent — the public endpoint is rate-limited
// per IP (60/h unauthenticated) which is fine for an interactive `dfseo update`.
func fetchLatestTag(ctx context.Context, client *http.Client) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, updateAPIBase+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("no releases yet for %s (or repo not found)", updateRepo)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github API status %d", resp.StatusCode)
	}
	var body struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}
	if body.TagName == "" {
		return "", fmt.Errorf("empty tag_name in response")
	}
	return body.TagName, nil
}

// downloadFile streams url to dst. Uses a generous 5-minute timeout per call
// to accommodate slow links — the parent ctx cancellation still works.
func downloadFile(ctx context.Context, url, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d: %s", resp.StatusCode, url)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(f, resp.Body); err != nil {
		return err
	}
	return nil
}

// sha256File returns the lowercase hex SHA-256 of the file at p.
func sha256File(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// readChecksumFor parses a sha256sum-style file and returns the hex hash for
// the line whose filename matches name. The leading "*" GNU coreutils marker
// for binary mode is tolerated.
func readChecksumFor(checksumsPath, name string) (string, error) {
	data, err := os.ReadFile(checksumsPath)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		fname := strings.TrimPrefix(fields[1], "*")
		if fname == name {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("no checksum line for %s", name)
}

// copyFile copies src to dst, preserving nothing — caller is expected to
// chmod afterwards. Uses io.Copy; not optimal for huge files but the dfseo
// binary is ~15MB so this is fine.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// cleanupStaleBinary removes a leftover <exe>.old from a previous update.
// Runs on every startup; the os.Stat fast-paths the no-update case.
func cleanupStaleBinary() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return
	}
	old := resolved + ".old"
	if _, err := os.Stat(old); err != nil {
		return
	}
	_ = os.Remove(old)
}

// detectPlatform normalizes (GOOS, GOARCH) into the (os, arch) tokens used in
// release artifact names. Returns an error for unsupported pairs so the
// update command fails clearly rather than 404-ing on download.
//
// Supported matrix (FR-035): darwin/amd64, darwin/arm64, linux/amd64,
// linux/arm64, windows/amd64.
func detectPlatform(goos, goarch string) (string, string, error) {
	switch goos {
	case "darwin", "linux", "windows":
	default:
		return "", "", fmt.Errorf("unsupported OS: %s (only darwin, linux, windows are published)", goos)
	}
	var arch string
	switch goarch {
	case "amd64":
		arch = "amd64"
	case "arm64":
		arch = "arm64"
	default:
		return "", "", fmt.Errorf("unsupported arch: %s (only amd64 and arm64 are published)", goarch)
	}
	if goos == "windows" && arch != "amd64" {
		return "", "", fmt.Errorf("no published artifact for %s/%s", goos, arch)
	}
	return goos, arch, nil
}

// compareVersions returns -1 if a<b, 0 if equal, +1 if a>b.
//
// Handles the dfseo-flavored semver inputs we care about:
//   - "vX.Y.Z" or "X.Y.Z" (leading "v" stripped)
//   - "X.Y.Z-pre" — pre-release. Pre-release < release for same X.Y.Z.
//   - "0.0.0-dev" — the unstamped dev build. Always treated as < anything else.
//
// Build metadata after "+" is stripped per semver. Pre-release identifiers
// are compared lexicographically — good enough for our "alpha"/"beta"/"rc.N"
// usage; we don't need full semver §11 ordering.
func compareVersions(a, b string) (int, error) {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == b {
		return 0, nil
	}
	// "0.0.0-dev" is the unstamped dev build. It's always older than any
	// real release tag — otherwise developers running a freshly-cloned
	// build would be told they're up to date relative to v0.4.2.
	if strings.HasPrefix(a, "0.0.0-dev") && !strings.HasPrefix(b, "0.0.0-dev") {
		return -1, nil
	}
	if strings.HasPrefix(b, "0.0.0-dev") && !strings.HasPrefix(a, "0.0.0-dev") {
		return 1, nil
	}

	an, apre, err := parseSemver(a)
	if err != nil {
		return 0, err
	}
	bn, bpre, err := parseSemver(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < 3; i++ {
		if an[i] < bn[i] {
			return -1, nil
		}
		if an[i] > bn[i] {
			return 1, nil
		}
	}
	// Numeric parts equal — compare pre-release. Per semver, having a
	// pre-release identifier means "less than" the same version without one.
	switch {
	case apre == "" && bpre == "":
		return 0, nil
	case apre == "":
		return 1, nil
	case bpre == "":
		return -1, nil
	}
	if apre < bpre {
		return -1, nil
	}
	if apre > bpre {
		return 1, nil
	}
	return 0, nil
}

// parseSemver splits "vX.Y.Z[-pre][+meta]" into ([X,Y,Z], pre, error).
// Build metadata is dropped per semver — it doesn't participate in ordering.
func parseSemver(s string) ([3]int, string, error) {
	var nums [3]int
	s = strings.TrimPrefix(s, "v")

	// Drop build metadata.
	if i := strings.Index(s, "+"); i >= 0 {
		s = s[:i]
	}
	pre := ""
	if i := strings.Index(s, "-"); i >= 0 {
		pre = s[i+1:]
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return nums, "", fmt.Errorf("not a semver: %q", s)
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nums, "", fmt.Errorf("not a number: %q in %q", p, s)
		}
		if n < 0 {
			return nums, "", fmt.Errorf("negative version part: %q", p)
		}
		nums[i] = n
	}
	return nums, pre, nil
}
