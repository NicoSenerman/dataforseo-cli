# Build / test / release targets for dfseo.
#
# DFSEO_VERSION can be overridden on the command line (e.g.
# `make build DFSEO_VERSION=v0.5.0`); otherwise it falls back to the
# closest git tag, then to "0.0.0-dev".
#
# Cross-platform release builds are owned by GoReleaser (see
# .goreleaser.yaml). `make release` runs the same pipeline CI runs;
# `make release-snapshot` builds locally without publishing.

.PHONY: build run test lint vet fmt tidy clean release release-snapshot generate-registry generate-registry-dry generate-samples generate-samples-dry

DFSEO_VERSION ?= $(shell git describe --tags --abbrev=0 2>/dev/null || echo 0.0.0-dev)
LDFLAGS = -s -w -X github.com/KLIXPERT-io/dataforseo-cli/internal/version.Version=$(DFSEO_VERSION)

build:
	go build -ldflags "$(LDFLAGS)" -o bin/dfseo ./cmd/dfseo

run:
	go run ./cmd/dfseo

# Refresh registry/*.yaml from the upstream DataForSEO OpenAPI spec.
# Curated fields (help_text, response_sample_ref, credit_cost, default_fields,
# defaults, example, file header comments) are preserved across regenerations.
# Override SPEC=path/to/local.yaml to run offline against a vendored copy.
generate-registry:
	go run ./cmd/gen --out-dir registry $(if $(SPEC),--spec $(SPEC),)

# Same as generate-registry but only reports per-file change counts; nothing
# is written to disk. Handy for spotting drift in CI.
generate-registry-dry:
	go run ./cmd/gen --out-dir registry --dry-run $(if $(SPEC),--spec $(SPEC),)

# Populate empty `response_sample` fields on registry entries (FR-033/FR-034).
# Source priority: live sandbox call (off by default; opt-in with SANDBOX=1
# AND DFSEO_LOGIN/DFSEO_PASSWORD set) → OpenAPI spec example/stub → leave
# untouched. Curated samples are never overwritten.
#
#   SPEC=path/to/spec.yaml  override the OpenAPI source (defaults to
#                           testdata/openapi/openapi_specification.yaml).
#   SANDBOX=1               enable the live-sandbox path.
generate-samples:
	go run ./cmd/gen-samples \
		--registry registry \
		$(if $(SPEC),--spec $(SPEC),) \
		$(if $(SANDBOX),--sandbox,)

# Same as generate-samples but reports per-file would-be counts; nothing is
# written to disk. Useful in CI to spot endpoints still missing samples.
generate-samples-dry:
	go run ./cmd/gen-samples \
		--registry registry \
		--dry-run \
		$(if $(SPEC),--spec $(SPEC),)

test:
	go test ./...

lint:
	golangci-lint run

vet:
	go vet ./...

fmt:
	gofmt -w .

tidy:
	go mod tidy

clean:
	rm -rf bin/ dist/

# Build the full release locally without publishing — same pipeline CI runs.
# Outputs end up in ./dist with the exact filenames a real release would
# carry, so you can hand-test scripts/install.sh against them
# (set DFSEO_MIRROR_URL=file://$PWD/dist).
release-snapshot:
	goreleaser release --snapshot --clean --skip=publish

# Run the real release. Requires GITHUB_TOKEN in the environment and a
# matching v* git tag. Normally invoked from CI via
# .github/workflows/release.yml, not by hand.
release:
	goreleaser release --clean
