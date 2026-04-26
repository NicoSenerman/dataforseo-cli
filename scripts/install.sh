#!/bin/sh
# install.sh — download and install the dfseo binary (FR-036).
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/KLIXPERT-io/dataforseo-cli/main/scripts/install.sh | sh
#
# Environment variables:
#   DFSEO_VERSION    pin a specific tag (e.g. v0.4.2). Default: latest GitHub release.
#   DFSEO_MIRROR_URL alternate base URL for downloads (R9 mitigation, PRD §11).
#                    The script appends "/dfseo_<version>_<os>_<arch>(.exe)?" and
#                    "/dfseo_<version>_checksums.txt" to this base. When unset,
#                    GitHub Releases is used.
#   DFSEO_INSTALL_DIR override install directory; default /usr/local/bin if root,
#                     else $HOME/.local/bin.
#   DFSEO_REPO       override "owner/repo"; default KLIXPERT-io/dataforseo-cli.
#
# This script is POSIX sh; it intentionally avoids bashisms so it works on
# Alpine /bin/sh and similar minimal busybox shells. shellcheck-clean.

set -eu

REPO="${DFSEO_REPO:-KLIXPERT-io/dataforseo-cli}"
GITHUB_API="https://api.github.com/repos/${REPO}"
GITHUB_DL="https://github.com/${REPO}/releases/download"

usage() {
    cat <<EOF
dfseo installer

Usage:
  install.sh [--help|--version]

Environment:
  DFSEO_VERSION      pin to a specific tag (e.g. v0.4.2)
  DFSEO_MIRROR_URL   alternate base URL for binaries + checksums
  DFSEO_INSTALL_DIR  override install dir (default /usr/local/bin or \$HOME/.local/bin)
  DFSEO_REPO         override "owner/repo" (default ${REPO})

Examples:
  curl -fsSL https://raw.githubusercontent.com/${REPO}/main/scripts/install.sh | sh
  DFSEO_VERSION=v0.4.2 sh install.sh
  DFSEO_MIRROR_URL=https://cdn.example.com/dfseo sh install.sh
EOF
}

# Print to stderr with a "dfseo:" prefix so installer noise can be split from
# the final installed-path line (which is the only thing on stdout).
log() {
    printf 'dfseo: %s\n' "$*" >&2
}

die() {
    log "error: $*"
    exit 1
}

# detect_os normalizes uname -s to one of: darwin, linux, windows.
detect_os() {
    os="$(uname -s 2>/dev/null || echo unknown)"
    case "$os" in
        Darwin) echo darwin ;;
        Linux)  echo linux ;;
        MINGW*|MSYS*|CYGWIN*) echo windows ;;
        *) die "unsupported OS: $os" ;;
    esac
}

# detect_arch normalizes uname -m to amd64 / arm64.
detect_arch() {
    arch="$(uname -m 2>/dev/null || echo unknown)"
    case "$arch" in
        x86_64|amd64) echo amd64 ;;
        arm64|aarch64) echo arm64 ;;
        *) die "unsupported arch: $arch (only amd64 and arm64 are published)" ;;
    esac
}

# pick_install_dir returns /usr/local/bin if running as root, else
# $HOME/.local/bin. DFSEO_INSTALL_DIR overrides both.
pick_install_dir() {
    if [ -n "${DFSEO_INSTALL_DIR:-}" ]; then
        echo "$DFSEO_INSTALL_DIR"
        return
    fi
    if [ "$(id -u)" = "0" ]; then
        echo "/usr/local/bin"
    else
        echo "${HOME}/.local/bin"
    fi
}

# need_cmd dies with a clear message if a required tool is missing.
need_cmd() {
    if ! command -v "$1" >/dev/null 2>&1; then
        die "required tool not found: $1"
    fi
}

# fetch downloads $1 to $2. Prefers curl, falls back to wget.
fetch() {
    url="$1"
    out="$2"
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL --retry 3 -o "$out" "$url"
    elif command -v wget >/dev/null 2>&1; then
        wget -q -O "$out" "$url"
    else
        die "neither curl nor wget is available"
    fi
}

# resolve_version returns DFSEO_VERSION if set, else queries the GitHub API
# for the latest release tag.
resolve_version() {
    if [ -n "${DFSEO_VERSION:-}" ]; then
        echo "$DFSEO_VERSION"
        return
    fi
    # Cheap JSON scrape — avoids a jq dependency. Matches the first
    # "tag_name": "vX.Y.Z" in the latest-release response.
    api_url="${GITHUB_API}/releases/latest"
    if ! tag=$(fetch_stdout "$api_url" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1); then
        die "could not query latest release from ${api_url}"
    fi
    if [ -z "$tag" ]; then
        die "no tag_name in GitHub API response (no releases yet?)"
    fi
    echo "$tag"
}

# fetch_stdout writes the body of $1 to stdout.
fetch_stdout() {
    url="$1"
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL --retry 3 "$url"
    elif command -v wget >/dev/null 2>&1; then
        wget -q -O - "$url"
    else
        die "neither curl nor wget is available"
    fi
}

# verify_checksum compares the sha256 of file $1 against $2 (the expected hex).
verify_checksum() {
    file="$1"
    want="$2"
    if command -v sha256sum >/dev/null 2>&1; then
        got=$(sha256sum "$file" | awk '{print $1}')
    elif command -v shasum >/dev/null 2>&1; then
        got=$(shasum -a 256 "$file" | awk '{print $1}')
    else
        die "neither sha256sum nor shasum is available"
    fi
    if [ "$got" != "$want" ]; then
        die "checksum mismatch: want=$want got=$got"
    fi
}

main() {
    case "${1:-}" in
        -h|--help|help)
            usage
            exit 0
            ;;
        -V|--version)
            printf 'dfseo installer (POSIX sh)\n'
            exit 0
            ;;
    esac

    need_cmd uname
    need_cmd awk

    os=$(detect_os)
    arch=$(detect_arch)
    version=$(resolve_version)
    install_dir=$(pick_install_dir)

    # Strip optional leading "v" for the artifact filename. Releases are
    # tagged "vX.Y.Z" but the artifact uses bare X.Y.Z.
    bare_version=$(echo "$version" | sed 's/^v//')

    ext=""
    if [ "$os" = "windows" ]; then
        ext=".exe"
    fi

    artifact="dfseo_${bare_version}_${os}_${arch}${ext}"
    checksums="dfseo_${bare_version}_checksums.txt"

    if [ -n "${DFSEO_MIRROR_URL:-}" ]; then
        # Mirror layout: <mirror>/<artifact>, <mirror>/<checksums>. No version
        # subdir is enforced; mirror operators can shape their URLs to match
        # the artifact filenames if they wish.
        mirror_base="${DFSEO_MIRROR_URL%/}"
        artifact_url="${mirror_base}/${artifact}"
        checksums_url="${mirror_base}/${checksums}"
        log "mirror: ${mirror_base}"
    else
        artifact_url="${GITHUB_DL}/${version}/${artifact}"
        checksums_url="${GITHUB_DL}/${version}/${checksums}"
    fi

    log "version:    ${version}"
    log "platform:   ${os}/${arch}"
    log "install to: ${install_dir}"

    tmp=$(mktemp -d 2>/dev/null || mktemp -d -t dfseo)
    trap 'rm -rf "$tmp"' EXIT INT TERM

    log "downloading ${artifact}"
    fetch "$artifact_url" "${tmp}/${artifact}"

    log "downloading ${checksums}"
    fetch "$checksums_url" "${tmp}/${checksums}"

    # Find the line matching our artifact and pull out the hex hash.
    want=$(awk -v f="$artifact" '$2 == f || $2 == "*"f {print $1}' "${tmp}/${checksums}" | head -n1)
    if [ -z "$want" ]; then
        die "no checksum line for ${artifact} in ${checksums}"
    fi

    log "verifying sha256"
    verify_checksum "${tmp}/${artifact}" "$want"

    # Create install dir; warn (don't fail) if we can't yet — mkdir -p succeeds
    # for an existing dir and creates parents otherwise.
    mkdir -p "$install_dir" 2>/dev/null || die "cannot create ${install_dir}"

    target="${install_dir}/dfseo"
    if [ "$os" = "windows" ]; then
        target="${install_dir}/dfseo.exe"
    fi

    # Install with chmod 755. cp + chmod (rather than mv) keeps tmp cleanup
    # simple and avoids cross-device-rename issues on some Linux setups.
    cp "${tmp}/${artifact}" "$target"
    chmod 0755 "$target"

    log "installed: ${target}"

    # The final path on stdout is the script's contract — programmatic callers
    # can capture it without parsing logs.
    printf '%s\n' "$target"

    # Friendly PATH hint when the install dir isn't on PATH yet.
    case ":${PATH}:" in
        *":${install_dir}:"*) ;;
        *)
            log "note: ${install_dir} is not in your PATH; add it (e.g. in ~/.profile):"
            log "      export PATH=\"${install_dir}:\$PATH\""
            ;;
    esac
}

main "$@"
