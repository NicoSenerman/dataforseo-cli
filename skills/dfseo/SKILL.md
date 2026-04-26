---
name: dfseo
description: Query the DataForSEO v3 API via the `dfseo` CLI — 400+ leaves across 12 categories (SERP, Labs, Backlinks, Keywords Data, On-Page, AI Optimization, Domain Analytics, Content Analysis, Business Data, Merchant, App Data, Appendix), plus an escape-hatch `dfseo call` for any v3 endpoint. Use when the user asks for SERP data, keyword research, competitor analysis, backlink data, or any DataForSEO query. Defaults to compact TOON output, supports JSONPath projection, and caches responses so filter iteration is free.
allowed-tools: Bash(dfseo:*)
---

# dfseo — DataForSEO v3 CLI

`dfseo` is a single-binary CLI that wraps the DataForSEO v3 API behind a
hierarchical command tree. It defaults to compact TOON output, strips
envelope noise, supports JSONPath filtering, and caches raw responses on
disk so repeat queries and filter iterations hit zero network and zero
credits.

## Discovery (always start here)

The CLI ships every v3 endpoint as a leaf. Don't try to remember them —
discover via `--help` at each level:

- `dfseo --help` — categories, global flags, top-level command tree.
- `dfseo <category> --help` — drill into a category
  (e.g. `dfseo labs google --help`).
- `dfseo <cat> <sub...> live --help` — at a leaf, help includes:
  - the full flag list with defaults and types,
  - **Mode**: `LIVE` or `TASK`,
  - **Credit cost** as a rough order-of-magnitude hint,
  - an **Example** invocation,
  - a **Response sample** block showing the shape returned after
    envelope strip.

**Read the Response sample block before constructing a call** — it is
the source of truth for what keys you can project with `--filter`.

## Categories

12 categories, all listed by `dfseo --help`:

`serp`, `labs`, `backlinks`, `keywords-data`, `onpage`, `ai-opt`,
`domain-analytics`, `content-analysis`, `business-data`, `merchant`,
`app-data`, `appendix`.

If no leaf exists for the path you need, use the escape hatch:

```
dfseo call <v3-path> --method POST --body '<json>'
dfseo call appendix/user_data --method GET
```

`call` runs the same auth + cache + format pipeline as synthesized
commands, so nothing else about your flow has to change.

## Constructing a call

1. Identify the leaf you need (e.g. `dfseo backlinks summary live`).
2. Read its `--help`, note required flags, scan the response sample
   for the keys you actually care about.
3. Build the call with only the required flags, and add
   `--filter 'items[*].{key1,key2}'` to project exactly those keys.
4. Parse the TOON output directly — it's structured and trivially
   re-tokenizes into JSON-equivalent data. If your stack doesn't grok
   TOON, pass `--format json`.

`items[*]` is the canonical filter prefix and works on every endpoint:
when an endpoint's post-strip is a bare list (e.g. `serp google locations`),
the CLI aliases `items` to the list root for you. Use `$..` for recursive
descent if you need to reach into nested shapes you didn't anticipate.

## Path-parameter flags

Some endpoints (locations, languages, a few appendix paths) accept an
OPTIONAL path-parameter flag to filter the response in-place. The flag
name comes from the OpenAPI spec param name:

```
# Without --country: returns ~80k global rows.
dfseo serp google locations --limit 0

# With --country: routes to /serp/google/locations/at and returns just
# Austrian rows. Cheaper and faster.
dfseo serp google locations --country at --limit 0
```

Each (path, value) pair caches independently, so iterating across
countries is free after the first hit per country.

## Locations: prefer `--location-code` over `--location-name`

When targeting SERP / Keywords Data calls by location, **always use
`--location-code`** (an integer like `2040` for Austria, `20048` for
Tyrol). `--location-name` (e.g. `"Tyrol,Austria"`) silently falls back
to a default location on mismatch — you'll get US results and not
notice. Resolve the code once via
`dfseo serp google locations --country <iso>`, then use the code
thereafter.

**Granularity asymmetry to know about:** SERP (Google/Bing/YouTube) and
Keywords Data (Google Ads) share one location DB and accept city/state
codes. **Labs is country-only** — passing a state code like 20048
silently degrades to country level (2040). For sub-country comparisons,
SERP can target Tyrol but Labs metrics will be Austria-wide.

**One name often resolves to multiple codes.** "Mayrhofen,Tyrol,Austria"
returns both `1000949` (City) and `9210491` (Municipality). Filter by
`location_type` to pick the right granularity for the question.

**`--language-code` has the same silent-fallback hazard as locations.**
Pair the language with the locale you actually want (`de` for AT/DE;
`en` returns English-locale SERPs without complaint).

## Pagination

There are TWO things called "limit" in this CLI — they're distinct on
purpose:

- **Global `--limit N`** (default 10) — **display-side truncation**
  applied AFTER the response is parsed. Free to change; cached
  responses are re-projected without a network call.
- **Leaf `--page-size N`** + **`--offset N`** — **upstream pagination**
  on the request body, supported by most Labs and Backlinks endpoints.
  Each `(page-size, offset)` is a distinct cache key; advancing pages
  costs credits, re-reading a page is free.

```
# Page 1 of keyword ideas (50 rows, billed once)
dfseo labs google keyword-ideas live --keywords pizza \
  --location-code 2840 --page-size 50 --offset 0

# Page 2 (50 more rows, billed once, distinct cache entry)
dfseo labs google keyword-ideas live --keywords pizza \
  --location-code 2840 --page-size 50 --offset 50
```

SERP organic endpoints have **no `--offset`** — use `--depth` (1–700
in one shot) and slice client-side via `--filter 'items[10:20]'` from
the cached response.

**SERP rank vs depth gotcha:** `--depth N` controls how many organic
positions are crawled, but `rank_absolute` in the response counts ALL
SERP elements — ads, local pack, knowledge panels, featured snippets.
A `--depth 10` query commonly yields organic items with absolute ranks
like 5, 6, 7, 11, 15, … For a clean "top N organic pages" list, filter
by type:

```
--filter 'items[?(@.type=="organic")].{rank_absolute,title,url}'
```

Some cursor-style endpoints expose `--offset-token`; the next token
comes back in the response body.

## Token efficiency

- **Default format (TOON)** is typically 40–70% smaller than the
  equivalent JSON on DataForSEO payloads.
- Prefer `--filter 'items[*].{title,url}'` over parsing a full result
  — project only the fields you'll actually reason about.
- `--limit N` truncates list-typed results (default: 10). Raise
  deliberately with `--limit 50`; use `--limit 0` only when you truly
  need every item.
- `--raw` is rarely what you want — it keeps the envelope
  (`tasks`, `status_code`, `cost`) and is bigger than the stripped
  default.

Filter syntax (ohler55/ojg JSONPath):

- `--filter 'items[*].{title,url}'` — project keys.
- `--filter 'items[?(@.rank_absolute<=5)].url'` — predicate filter.

## Async tasks for agents

**Decision rule: if you don't need the response in this turn, prefer task
mode — it's roughly half the credit cost of `live`.**

Most SERP and Labs endpoints expose a `task` subcommand alongside
`live`. Submit fire-and-forget, then retrieve later — DataForSEO holds
results for hours, and `dfseo` persists the task ID locally so you can
resume across sessions.

```
# Fire-and-forget. Exits immediately with the task ID + record path.
dfseo serp google organic task --keyword pizza --location-code 2840 --language-code en

# In a later turn (or another agent run), pull the result.
# While queued, this prints {ok: true, status: in_progress, id: ...} with exit 0.
dfseo task get <id>

# Block now until the task is done (Ctrl-C prints a resume hint).
dfseo task wait <id>

# Inline equivalent of submit + wait.
dfseo serp google organic task --keyword pizza --location-code 2840 --language-code en --wait

# Inspect persisted records.
dfseo task list
dfseo task delete <id>   # local-only; the task on DataForSEO is unaffected
```

Polling uses exponential backoff `2s → 4s → 8s → 16s → 30s` (cap 30s,
no overall timeout). `status_code` 20100 ("Task In Queue") and the
4060x family render as `status: in_progress` with exit 0 — they are not
errors and should not trigger your retry branch.

## Caching

- Repeating the same call (same method + path + canonical body +
  environment) hits the disk cache and returns in **<50ms** — **zero
  credits**.
- This means you can iterate on `--filter` / `--limit` / `--format`
  against a cached response without paying for each tweak. Change the
  request body, `--page-size`, `--offset`, or a path-param flag, and
  you're back to a network call.
- `--no-cache` bypasses the cache for a single guaranteed-fresh fetch.
- `--cache-ttl 0` skips the write (read still allowed if a cached
  entry exists within its own TTL); default TTL is `24h`.
- Sandbox and live caches are isolated.

Inspection:

- `dfseo cache path`  — print the resolved cache directory.
- `dfseo cache stats` — entry count, bytes, hit/miss counters.
- `dfseo cache clean` — delete expired entries and enforce LRU caps.

## Global flags

| Flag | Default | Purpose |
| --- | --- | --- |
| `--format` | `toon` | Output format: `toon`, `json`, or `table`. |
| `--filter` | *(none)* | JSONPath applied before formatting. |
| `--raw` | `false` | Emit full envelope (tasks / status_code / …). |
| `--limit` | `10` | **Display-side** truncation of list results. `0` = unlimited. Distinct from leaf-level `--page-size`. |
| `--sandbox` | `false` | Route to `sandbox.dataforseo.com`. |
| `--live` | `false` | Route to `api.dataforseo.com`. |
| `--no-cache` | `false` | Bypass cache read **and** write. |
| `--cache-ttl` | `24h` | Cache TTL. `0` = no cache. |
| `-v`, `--verbose` | `false` | Print redacted HTTP req/resp to stderr. |

## Error handling

Every error lands on **stdout** in the chosen format, with a stable
shape: `ok: false`, `status_code`, `status_message`, `hint`, `endpoint`,
`cached`. Exit code is non-zero.

Branch on `status_code` for retry logic:

- `40101` — auth failed. Surface to the user; retrying won't help.
  Run `dfseo init`, or set `DFSEO_LOGIN` / `DFSEO_PASSWORD`.
- `40202` — rate or plan limit. Back off, or pivot to a cheaper
  endpoint / cached data.
- `405xx` — validation error. Re-read the leaf `--help` and fix the
  request.
- `5xxxx` — upstream transient. Safe to retry with backoff.

Exit codes:

| Code | Meaning |
| ---- | ------- |
| 0 | success |
| 1 | usage / flag error |
| 2 | authentication failure |
| 3 | API error (status_code ≥ 40000) |
| 4 | filter / parse error |
| 6 | network / timeout |
| 7 | cache / filesystem error |

## Auth & routing

Run `dfseo init` once (stores credentials in the OS keychain), or set
`DFSEO_LOGIN` / `DFSEO_PASSWORD` (env vars win) for headless / CI.
The API password is the one in the DataForSEO console — not the
dashboard login. `--sandbox` / `--live` override routing per-call;
caches are env-namespaced.
