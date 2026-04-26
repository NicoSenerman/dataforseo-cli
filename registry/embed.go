// Package registryfiles exposes the embedded YAML registry as a filesystem
// consumers can read at runtime. The YAML files (and any response samples they
// reference) live alongside this file in /registry and are baked into the
// binary via //go:embed so the CLI ships as a single static artifact.
//
// The package is intentionally tiny: it exists only to anchor the go:embed
// directive at the module root. All parsing and validation lives in
// internal/registry.
package registryfiles

import "embed"

// FS is the read-only filesystem containing every *.yaml / *.yml file and any
// sibling response-sample files shipped with the binary. The directory is
// walked lazily by internal/registry.Load().
//
// The patterns must each match at least one file at build time, so we only
// list *.yaml (placeholder.yaml is always present). Category files and sample
// bundles added later will be picked up automatically — go:embed is recursive
// for plain-glob patterns when they include a subdirectory path.
//
//go:embed *.yaml
var FS embed.FS
