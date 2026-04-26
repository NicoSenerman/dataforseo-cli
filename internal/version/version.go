// Package version holds build-stamped version metadata shared across packages.
// main.Version in cmd/dfseo is kept in sync via -ldflags at build time.
package version

// Version is the CLI semver string, overridable via -ldflags "-X github.com/KLIXPERT-io/dataforseo-cli/internal/version.Version=..."
var Version = "0.0.0-dev"

// OpenAPISpecSHA is the pinned DataForSEO OpenAPI spec commit SHA (FR-049).
// Captured from
// https://github.com/dataforseo/OpenApiDocumentation at registry-regeneration
// time (`make generate-registry` reads from
// raw.githubusercontent.com/.../master/openapi_specification.yaml). Override
// at release-build time via -ldflags
// "-X github.com/KLIXPERT-io/dataforseo-cli/internal/version.OpenAPISpecSHA=<sha>".
var OpenAPISpecSHA = "2d905ad34863444e2f1eb4272f8c9569032e4628"
