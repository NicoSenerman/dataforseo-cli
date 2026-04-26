# Changelog

All notable changes to `dfseo` are documented here. This project adheres
to Semantic Versioning per **FR-051**:

- **MAJOR** — removed commands, renamed required flags, or output-shape
  changes (success or error envelope).
- **MINOR** — additive: new commands, new optional flags, richer
  response samples, new hints that don't change exit-code semantics.
- **PATCH** — bug fixes and additional hints for existing status codes.

## [Unreleased] — v0.5 (in progress)

### Changed

- **Release pipeline now driven by GoReleaser.** The hand-rolled
  `make build-all` + `release.yml` build matrix is replaced by
  [`.goreleaser.yaml`](./.goreleaser.yaml) and a slim
  `goreleaser/goreleaser-action@v6` workflow. Artifact contract is
  unchanged on purpose — releases still publish raw binaries named
  `dfseo_<bare>_<os>_<arch>(.exe)?` plus a single
  `dfseo_<bare>_checksums.txt`, so `scripts/install.sh` and the
  compiled-in `dfseo update` self-update keep working against any tag,
  old or new. New `make` targets: `release-snapshot` (local dry-run via
  `goreleaser release --snapshot --clean --skip=publish`) and
  `release` (CI).
- **Install docs split into a dedicated [`INSTALL.md`](./INSTALL.md).**
  The README install section is now a 3-line one-liner + link.

### Added

- **Distribution: cross-compile + install script + GitHub Actions
  release + self-update** (FR-035/036/037/039).
  - GoReleaser cross-compiles the five release platforms
    (darwin/amd64, darwin/arm64, linux/amd64, linux/arm64,
    windows/amd64) with stamped `-X internal/version.Version=<tag>`
    and a sibling `dfseo_<bare>_checksums.txt`.
  - `scripts/install.sh` (POSIX sh, shellcheck-clean): detects OS/arch,
    downloads the matching binary from the latest GitHub release,
    verifies SHA-256, installs to `/usr/local/bin/dfseo` (root) or
    `$HOME/.local/bin/dfseo` otherwise. Honors `DFSEO_VERSION` for
    pinning and `DFSEO_MIRROR_URL` as an alternate CDN base (R9
    mitigation, PRD §11). Final install path is the only stdout line.
  - `.github/workflows/release.yml` runs on tag push (`v*`) and hands
    off to GoReleaser, which cross-compiles the matrix, generates the
    checksums file, and creates a GitHub Release with auto-generated
    notes.
  - `dfseo update` self-updates from GitHub releases. `--check`
    reports without installing; `--version <tag>` pins. Atomic swap
    (`os.Rename` to `<exe>.old`, copy in new binary, re-exec). On
    Windows the new binary is staged alongside as `dfseo.new.exe`
    with manual-swap instructions printed.
- **Async task subcommands** (FR-025/026/027). Task-mode endpoints
  expose a `task` subcommand alongside `live` — e.g. `dfseo serp google
  organic task --keyword pizza --location-code 2840 --language-code
  en`. Submission is fire-and-forget by default: the CLI prints the
  task ID and persists `{id, endpoint, task_get_path, submitted_at,
  body}` to `~/.config/dfseo/tasks/<id>.json`, exit 0.
- `dfseo task get <id>` fetches `/task_get/<id>`. While the task is
  still queued, output is `{ok: true, status: in_progress, id: ...}`
  with exit 0 — not an error. `status_code` 20100 ("Task In Queue")
  and the 4060x handler-limit family map to `in_progress`.
- `dfseo task list` enumerates persisted records; `dfseo task delete
  <id>` removes the local record (the task on DataForSEO's side is
  unaffected — DataForSEO remains the source of truth for task IDs).
- `dfseo task wait <id>` and the inline `--wait` flag block until the
  task is done. Polling uses exponential backoff `2s → 4s → 8s →
  16s → 30s` (cap 30s, no overall timeout). Ctrl-C exits 130 and
  prints a resume hint (`dfseo task get <id>` plus the local record
  path).
- **OpenAPI path-parameter support.** Endpoints whose v3 path contains
  a path parameter (e.g. `serp/google/locations/{country}`) are now
  first-class CLI leaves with the parameter exposed as a flag — for
  example `dfseo serp google locations --country at`. When a bare
  endpoint and a parameterised sibling both exist (`/locations` and
  `/locations/{country}`), they're merged into a single leaf with an
  optional flag: omitting it hits the bare URL, supplying it hits the
  parameterised URL. Each `(path, value)` pair caches independently.
  17 endpoints become first-class via this change (16 sibling-pair
  merges + 1 truly new).

### Changed

- **Body `--limit` renamed to `--page-size`** on endpoints that paginate
  upstream (most Labs and Backlinks endpoints). The wire body key stays
  `"limit"` — only the CLI flag name changed. This disambiguates the
  request-side page size (max 1000, DataForSEO-side) from the global
  `--limit` display-truncation flag (default 10, client-side).
  **Breaking:** scripts that passed `--limit N` for upstream pagination
  must switch to `--page-size N`.

## [0.1.0] — 2026-04-24 — v0.1 MVP

### Added

- Initial v0.1 MVP: Cobra root with persistent global flags
  (`--format`, `--filter`, `--raw`, `--limit`, `--sandbox`, `--live`,
  `--no-cache`, `--cache-ttl`, `--verbose`, `--log-off`), `dfseo
  version`, `dfseo completion`.
- Structured error model: stable `ok/status_code/status_message/hint/
  endpoint/cached` shape on stdout in the selected format, plus the
  FR-045 exit-code table (0 success, 1 usage, 2 auth, 3 API, 4 filter,
  6 network, 7 cache; 5 reserved for v0.5 partial-batch).
- Config + keychain credentials: `dfseo init` / `dfseo auth`, keychain
  backend (macOS Keychain, Linux libsecret, Windows Credential
  Manager), env-var override (`DFSEO_LOGIN` / `DFSEO_PASSWORD`),
  masked-password TTY detection.
- HTTP client: basic auth, sandbox/live routing, 5xx retry with
  jittered backoff, `--verbose` with header redaction.
- Filesystem cache: sha256 keys over canonical JSON, env-namespaced
  layout (`<cache>/<env>/<category>/<sha>.json`), TTL + LRU eviction
  (10k entries / 500MB → 8k / 400MB), atomic writes, opportunistic GC,
  counters. `dfseo cache clean|stats|path` subcommands.
- Response pipeline: envelope strip with multi-task concat, JSONPath
  filter (ohler55/ojg), TOON / JSON / table formatters, `--limit`.
- YAML-driven command registry (`internal/registry` + `registry/*.yaml`)
  with a synthesizer that produces Cobra leaves satisfying the FR-032
  help contract (Mode, Cost, Example, Response sample, Flags).
- Generic `dfseo call <path>` escape hatch for any v3 path not yet
  registered.
- **SERP (3 endpoints)**: `serp google organic live`, `serp bing
  organic live`, `serp youtube organic live`.
- **DataForSEO Labs (5 endpoints, Google)**: `keyword-overview`,
  `keyword-ideas`, `keyword-suggestions`, `ranked-keywords`,
  `competitors-domain` (all `live`).
- **Backlinks (5 endpoints)**: `summary`, `backlinks`,
  `referring-domains`, `anchors`, `bulk-ranks` (all `live`).

### Deferred to v0.5

- **Async task subcommands** (`task post|get|list|delete|wait`) for
  the cheaper asynchronous DataForSEO endpoints.
- **Batch input**: `--file`, stdin, auto-chunk into 100-item batches,
  `--dry-run` preview.
- **Endpoint coverage ≥90%** of the DataForSEO v3 surface (v0.1 ships
  13 endpoints across 3 categories).
- **OpenAPI-seeded registry generator** (`make generate-registry`) so
  new endpoints are one spec-bump away.
- **Build-time response-sample generation** + `dfseo schema <cmd>` for
  machine-readable sample extraction.
- **Per-endpoint default-field projection curation** (3 Labs endpoints
  currently ship without curated `default_fields`).
- **`--summary` aggregate output mode.**
- **Nice-to-haves**: `dfseo auth status`, typo-suggest on unknown
  commands, telemetry, cache-debug flags, `--dry-run`.
- **Rotated JSONL request log** + `dfseo logs tail|stats`.
- **Distribution**: cross-compile, install script, GitHub Actions
  release workflow, `dfseo self-update`.
- **Nightly OpenAPI drift detector** (FR-050).
