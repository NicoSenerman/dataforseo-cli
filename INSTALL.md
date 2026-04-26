# Installing `dfseo`

`dfseo` ships as a single statically-linked binary for five platforms:

| OS      | Architectures   |
| ------- | --------------- |
| macOS   | amd64, arm64    |
| Linux   | amd64, arm64    |
| Windows | amd64           |

Pick the path that fits your platform — every method delivers the same binary and stamps the same release tag into `dfseo version`.

## macOS / Linux — one-liner

```sh
curl -fsSL https://raw.githubusercontent.com/KLIXPERT-io/dataforseo-cli/main/scripts/install.sh | sh
```

The installer detects your OS (`darwin` / `linux`) and architecture (`amd64` / `arm64`), downloads the matching binary plus `dfseo_<version>_checksums.txt`, verifies SHA-256, and installs to `/usr/local/bin/dfseo` if you're root or `$HOME/.local/bin/dfseo` otherwise. The final install path is the only thing on stdout, so programmatic callers can capture it:

```sh
INSTALL_PATH=$(curl -fsSL https://raw.githubusercontent.com/KLIXPERT-io/dataforseo-cli/main/scripts/install.sh | sh)
```

### Pin a version or override the install location

```sh
DFSEO_VERSION=v0.5.0 \
DFSEO_INSTALL_DIR="$HOME/bin" \
  curl -fsSL https://raw.githubusercontent.com/KLIXPERT-io/dataforseo-cli/main/scripts/install.sh | sh
```

### Use a CDN mirror (R9 mitigation, PRD §11)

If GitHub Releases is blocked or slow, point the installer at a mirror that hosts the same artifact filenames at a flat layout:

```sh
DFSEO_MIRROR_URL=https://cdn.example.com/dfseo \
  curl -fsSL https://raw.githubusercontent.com/KLIXPERT-io/dataforseo-cli/main/scripts/install.sh | sh
```

The script appends `/dfseo_<version>_<os>_<arch>(.exe)?` and `/dfseo_<version>_checksums.txt` to the mirror base.

Run `sh install.sh --help` for the full env-var reference (`DFSEO_VERSION`, `DFSEO_INSTALL_DIR`, `DFSEO_MIRROR_URL`, `DFSEO_REPO`).

## Windows — manual download

There is no PowerShell installer yet. Grab `dfseo_<version>_windows_amd64.exe` and `dfseo_<version>_checksums.txt` from the [Releases page](https://github.com/KLIXPERT-io/dataforseo-cli/releases/latest):

```powershell
$ver = '0.5.0'   # or your pinned version (without the leading v)
$base = "https://github.com/KLIXPERT-io/dataforseo-cli/releases/download/v$ver"

Invoke-WebRequest "$base/dfseo_${ver}_windows_amd64.exe" -OutFile dfseo.exe
Invoke-WebRequest "$base/dfseo_${ver}_checksums.txt"     -OutFile checksums.txt

# Verify
$expected = (Select-String -Path checksums.txt -Pattern "dfseo_${ver}_windows_amd64.exe").Line.Split(' ')[0].ToLower()
$actual   = (Get-FileHash -Algorithm SHA256 dfseo.exe).Hash.ToLower()
if ($expected -ne $actual) { throw "checksum mismatch" }

# Install (no admin required)
$dest = "$env:LOCALAPPDATA\Programs\dfseo"
New-Item -ItemType Directory -Force -Path $dest | Out-Null
Move-Item -Force dfseo.exe "$dest\dfseo.exe"
```

Add `$env:LOCALAPPDATA\Programs\dfseo` to your `PATH` (`setx PATH "$env:LOCALAPPDATA\Programs\dfseo;%PATH%"`).

> First run may show a SmartScreen warning because the binary is not Authenticode-signed. Choose **Run anyway**, or verify the SHA-256 yourself as shown above.

## Manual download (any platform)

Releases publish raw binaries (no tar/zip wrapper):

| Platform        | Asset                                     |
| --------------- | ----------------------------------------- |
| Linux amd64     | `dfseo_<version>_linux_amd64`             |
| Linux arm64     | `dfseo_<version>_linux_arm64`             |
| macOS amd64     | `dfseo_<version>_darwin_amd64`            |
| macOS arm64     | `dfseo_<version>_darwin_arm64`            |
| Windows amd64   | `dfseo_<version>_windows_amd64.exe`       |
| All checksums   | `dfseo_<version>_checksums.txt`           |

Verify, `chmod +x`, move onto your `$PATH`:

```sh
ver=0.5.0
base="https://github.com/KLIXPERT-io/dataforseo-cli/releases/download/v${ver}"
asset="dfseo_${ver}_linux_amd64"

curl -fsSLO "${base}/${asset}"
curl -fsSLO "${base}/dfseo_${ver}_checksums.txt"
shasum -a 256 -c "dfseo_${ver}_checksums.txt" --ignore-missing

chmod +x "${asset}"
sudo mv "${asset}" /usr/local/bin/dfseo
```

## With a Go toolchain

```sh
go install github.com/KLIXPERT-io/dataforseo-cli/cmd/dfseo@latest
```

The binary lands in `$(go env GOBIN)` (or `$(go env GOPATH)/bin`). Note: this build does **not** embed the release tag — `dfseo version` will report `0.0.0-dev`, and built-in self-update is disabled until the binary is replaced via the install script or a release download.

Requires **Go 1.25+** (see `go.mod`).

## From source

```sh
git clone https://github.com/KLIXPERT-io/dataforseo-cli.git
cd dataforseo-cli
make build           # local build → ./bin/dfseo, version stamped from `git describe`
make release-snapshot   # full cross-platform build into ./dist (no publish)
```

`make release-snapshot` shells out to GoReleaser and produces the same artifacts the CI release pipeline does (`dfseo_<version>_<os>_<arch>(.exe)?` plus `dfseo_<version>_checksums.txt`). Useful for local mirror testing — set `DFSEO_MIRROR_URL=file://$PWD/dist` and run `scripts/install.sh`.

## Self-update

Once installed, `dfseo` can update itself in place:

```sh
dfseo update --check          # report whether a newer release is available
dfseo update                  # download, verify SHA-256, atomic-swap, re-exec
dfseo update --version v0.5.0 # pin to a specific tag
```

The update path downloads the same `dfseo_<version>_<os>_<arch>(.exe)?` + `dfseo_<version>_checksums.txt` pair the install script uses, so any mirror that serves install-script clients also serves self-update clients.

> On Windows, `dfseo update` cannot rename a running `.exe` in place. The new binary is written next to the running one and the command prints a one-line manual-swap instruction.

### Disabling self-update

`dfseo update` only runs when invoked. There is no background updater, so simply not running it is enough. Self-update is also a no-op when:

- the binary is not writable by the current user (e.g. installed under `/opt/homebrew` or `/usr/local/Cellar` by a package manager), or
- the running binary was built with `go install` (no embedded release tag, so version comparison is skipped).

## Verifying checksums manually

Every release ships a single `dfseo_<version>_checksums.txt` covering all five binaries:

```sh
ver=0.5.0
base="https://github.com/KLIXPERT-io/dataforseo-cli/releases/download/v${ver}"

curl -fsSLO "${base}/dfseo_${ver}_linux_amd64"
curl -fsSLO "${base}/dfseo_${ver}_checksums.txt"
shasum -a 256 -c "dfseo_${ver}_checksums.txt" --ignore-missing
```

The `--ignore-missing` flag lets you verify a single asset without downloading the whole matrix.

## Cutting a release (maintainers)

Releases are tag-driven. Pushing a tag matching `v*` triggers `.github/workflows/release.yml`, which runs GoReleaser against [`.goreleaser.yaml`](./.goreleaser.yaml) to produce the five binaries, the checksums file, and the GitHub Release.

```sh
# 1. Update CHANGELOG.md (move Unreleased → vX.Y.Z, set the date).
# 2. Tag and push.
git tag v0.5.0
git push origin v0.5.0
```

CI does the rest. To dry-run the same pipeline locally without publishing:

```sh
make release-snapshot   # outputs to ./dist; never touches GitHub
```

Goreleaser must be installed locally (`brew install goreleaser` on macOS) for the snapshot target.

## Uninstalling

```sh
rm "$(command -v dfseo)"
```

```powershell
Remove-Item "$env:LOCALAPPDATA\Programs\dfseo\dfseo.exe"
```

To also wipe per-user state (cache, logs, request log) installed by the CLI itself, see `dfseo --help` for the relevant `cache clear` and config-directory commands — `INSTALL.md` only covers binary install/uninstall.
