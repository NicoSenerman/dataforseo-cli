// Package openapigen implements the OpenAPI-seeded registry generator
// (FR-003). It parses the upstream DataForSEO OpenAPI 3.0 YAML, derives a
// candidate Entry per path/method, categorizes entries into registry/<cat>.yaml
// files, and merges the result against existing on-disk YAML so manually-
// curated fields (`help_text`, `response_sample_ref`, `credit_cost`,
// `default_fields`, plus any `notes`/comments) survive a regeneration.
//
// The generator binary lives in /cmd/gen and is invoked via
// `make generate-registry`. It is deliberately decoupled from the runtime
// registry loader: at runtime the CLI embeds /registry/*.yaml and never touches
// the OpenAPI spec — the binary stays self-contained per PRD §7
// "OpenAPI seeding at build time".
package openapigen

// openAPIDoc is the subset of an OpenAPI 3.0 document we care about. The
// upstream DataForSEO spec is large (thousands of paths) but we only need
// per-path operations (tags, summary/description, requestBody schema, path
// parameters) to seed Entry shells. Fields we don't read are ignored by yaml.v3
// without complaint.
type openAPIDoc struct {
	OpenAPI    string                       `yaml:"openapi"`
	Info       openAPIInfo                  `yaml:"info"`
	Paths      map[string]openAPIPathItem   `yaml:"paths"`
	Components openAPIComponents            `yaml:"components"`
}

type openAPIInfo struct {
	Title   string `yaml:"title"`
	Version string `yaml:"version"`
}

// openAPIPathItem holds operations keyed by HTTP method. We only inspect
// `get` and `post` — DataForSEO doesn't use other verbs in v3.
type openAPIPathItem struct {
	Get    *openAPIOperation `yaml:"get"`
	Post   *openAPIOperation `yaml:"post"`
	Put    *openAPIOperation `yaml:"put"`
	Delete *openAPIOperation `yaml:"delete"`
}

type openAPIOperation struct {
	Tags        []string                   `yaml:"tags"`
	OperationID string                     `yaml:"operationId"`
	Summary     string                     `yaml:"summary"`
	Description string                     `yaml:"description"`
	Parameters  []openAPIParameter         `yaml:"parameters"`
	RequestBody *openAPIRequestBody        `yaml:"requestBody"`
	Responses   map[string]openAPIResponse `yaml:"responses"`
	Deprecated  bool                       `yaml:"deprecated"`
}

type openAPIParameter struct {
	Name        string         `yaml:"name"`
	In          string         `yaml:"in"` // "path", "query", "header", "cookie"
	Required    bool           `yaml:"required"`
	Description string         `yaml:"description"`
	Schema      *openAPISchema `yaml:"schema"`
}

type openAPIRequestBody struct {
	Required bool                         `yaml:"required"`
	Content  map[string]openAPIMediaType  `yaml:"content"`
}

type openAPIMediaType struct {
	Schema *openAPISchema `yaml:"schema"`
}

type openAPIResponse struct {
	Description string                      `yaml:"description"`
	Content     map[string]openAPIMediaType `yaml:"content"`
}

// openAPISchema is intentionally permissive — only the fields the generator
// needs to derive flag types are unmarshalled. The upstream spec uses
// `oneOf`/`allOf` heavily; we resolve through the first concrete object we
// can find, which is "good enough" for generating a flag scaffold.
type openAPISchema struct {
	Ref         string                    `yaml:"$ref"`
	Type        string                    `yaml:"type"`
	Format      string                    `yaml:"format"`
	Description string                    `yaml:"description"`
	Items       *openAPISchema            `yaml:"items"`
	Properties  map[string]*openAPISchema `yaml:"properties"`
	Required    []string                  `yaml:"required"`
	OneOf       []*openAPISchema          `yaml:"oneOf"`
	AllOf       []*openAPISchema          `yaml:"allOf"`
	AnyOf       []*openAPISchema          `yaml:"anyOf"`
	Enum        []any                     `yaml:"enum"`
	Default     any                       `yaml:"default"`
	Example     any                       `yaml:"example"`
}

type openAPIComponents struct {
	Schemas map[string]*openAPISchema `yaml:"schemas"`
}
