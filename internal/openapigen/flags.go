package openapigen

import (
	"sort"
	"strings"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
)

// deriveFlags produces a Flag slice from an OpenAPI operation. For POST
// endpoints the flags come from the request-body schema's top-level
// properties; for GET endpoints they come from the `parameters: in=query`
// list. Path parameters (in=path) are excluded — they're rendered as
// positional args by the synthesizer, not flags.
//
// The mapping is best-effort: DataForSEO's request bodies are typically
// `array<object>` (each array element is one task), so we resolve through
// `items` and pick up the first concrete object schema. When the schema is
// behind a `$ref`, we look it up in the components map. If the schema can't
// be resolved, we return zero flags rather than fail — the curator can fill
// flags by hand and the file's other curated fields still survive merge.
func deriveFlags(op *openAPIOperation, schemas map[string]*openAPISchema, method string) []registry.Flag {
	if op == nil {
		return nil
	}

	method = strings.ToUpper(strings.TrimSpace(method))
	switch method {
	case "GET":
		return deriveQueryFlags(op.Parameters)
	case "POST":
		return deriveBodyFlags(op.RequestBody, schemas)
	}
	return nil
}

// deriveQueryFlags maps OpenAPI parameter objects (in=query) to registry
// flags. Path parameters are skipped.
func deriveQueryFlags(params []openAPIParameter) []registry.Flag {
	out := make([]registry.Flag, 0, len(params))
	for _, p := range params {
		if strings.EqualFold(p.In, "path") {
			continue
		}
		if !strings.EqualFold(p.In, "query") {
			continue
		}
		flagName := kebab(p.Name)
		queryKey := ""
		if flagName != p.Name {
			// Snake-cased original differs from kebab flag name; preserve
			// the wire key explicitly so the synthesizer doesn't have to
			// reverse-engineer it.
			queryKey = p.Name
		}
		out = append(out, registry.Flag{
			Name:     flagName,
			Type:     schemaToFlagType(p.Schema),
			Required: p.Required,
			Help:     trimDesc(p.Description),
			QueryKey: queryKey,
			Default:  defaultFromSchema(p.Schema),
		})
	}
	sortFlags(out)
	return out
}

// deriveBodyFlags pulls top-level properties from the request body's first
// JSON content type. DataForSEO bodies are arrays of task objects, so we
// resolve through items → object → properties.
func deriveBodyFlags(body *openAPIRequestBody, schemas map[string]*openAPISchema) []registry.Flag {
	if body == nil {
		return nil
	}
	mt, ok := body.Content["application/json"]
	if !ok {
		// Some specs only declare "*/*"; try the first available media type.
		for _, m := range body.Content {
			mt = m
			ok = true
			break
		}
	}
	if !ok || mt.Schema == nil {
		return nil
	}

	props := resolveTopLevelProps(mt.Schema, schemas, 0)
	if len(props) == 0 {
		return nil
	}

	// Required properties: collected from whichever schema layer first
	// declared `required`. Conservative — we'd rather mark too few as
	// required than block valid invocations.
	required := collectRequired(mt.Schema, schemas, 0)
	requiredSet := make(map[string]struct{}, len(required))
	for _, r := range required {
		requiredSet[r] = struct{}{}
	}

	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]registry.Flag, 0, len(keys))
	for _, k := range keys {
		s := props[k]
		flagName := kebab(k)
		bodyKey := ""
		if flagName != k {
			bodyKey = k
		}
		// Special case: the body property `limit` collides with the global
		// persistent --limit flag (display truncation, FR-014). Cobra would
		// silently resolve the leaf-level flag, so `--limit N` would set the
		// API page size instead of the display cap. Rename the body flag to
		// `--page-size` and pin the wire key to `limit` so DataForSEO still
		// receives `{"limit": N, ...}`. Query-side `limit` (e.g. on
		// tasks_ready endpoints) is intentionally left alone — it's a
		// different surface and not in scope here.
		if k == "limit" {
			flagName = "page-size"
			bodyKey = "limit"
		}
		_, isReq := requiredSet[k]
		out = append(out, registry.Flag{
			Name:     flagName,
			Type:     schemaToFlagType(s),
			Required: isReq,
			Help:     trimDesc(schemaDesc(s)),
			BodyKey:  bodyKey,
			Default:  defaultFromSchema(s),
		})
	}
	return out
}

// resolveTopLevelProps walks through array/object/oneOf/allOf wrappers to find
// the first concrete property map. depth guards against $ref cycles.
func resolveTopLevelProps(s *openAPISchema, schemas map[string]*openAPISchema, depth int) map[string]*openAPISchema {
	if s == nil || depth > 8 {
		return nil
	}
	if s.Ref != "" {
		return resolveTopLevelProps(resolveRef(s.Ref, schemas), schemas, depth+1)
	}
	if s.Type == "array" && s.Items != nil {
		return resolveTopLevelProps(s.Items, schemas, depth+1)
	}
	if len(s.Properties) > 0 {
		return s.Properties
	}
	for _, child := range s.OneOf {
		if p := resolveTopLevelProps(child, schemas, depth+1); len(p) > 0 {
			return p
		}
	}
	for _, child := range s.AllOf {
		if p := resolveTopLevelProps(child, schemas, depth+1); len(p) > 0 {
			return p
		}
	}
	for _, child := range s.AnyOf {
		if p := resolveTopLevelProps(child, schemas, depth+1); len(p) > 0 {
			return p
		}
	}
	return nil
}

func collectRequired(s *openAPISchema, schemas map[string]*openAPISchema, depth int) []string {
	if s == nil || depth > 8 {
		return nil
	}
	if s.Ref != "" {
		return collectRequired(resolveRef(s.Ref, schemas), schemas, depth+1)
	}
	if s.Type == "array" && s.Items != nil {
		return collectRequired(s.Items, schemas, depth+1)
	}
	if len(s.Required) > 0 {
		return s.Required
	}
	for _, child := range s.OneOf {
		if r := collectRequired(child, schemas, depth+1); len(r) > 0 {
			return r
		}
	}
	for _, child := range s.AllOf {
		if r := collectRequired(child, schemas, depth+1); len(r) > 0 {
			return r
		}
	}
	return nil
}

// resolveRef looks up a "#/components/schemas/Foo" pointer.
func resolveRef(ref string, schemas map[string]*openAPISchema) *openAPISchema {
	const prefix = "#/components/schemas/"
	if !strings.HasPrefix(ref, prefix) {
		return nil
	}
	name := strings.TrimPrefix(ref, prefix)
	return schemas[name]
}

// schemaToFlagType maps an OpenAPI scalar type to a registry flag type. The
// registry supports: string, int, bool, stringSlice, duration. We don't emit
// `duration` from the spec — DataForSEO uses raw seconds/minutes ints — so
// every numeric becomes int, every array becomes stringSlice, and everything
// else falls back to string.
func schemaToFlagType(s *openAPISchema) string {
	if s == nil {
		return "string"
	}
	switch strings.ToLower(s.Type) {
	case "integer", "number":
		return "int"
	case "boolean":
		return "bool"
	case "array":
		return "stringSlice"
	case "string":
		return "string"
	}
	// Some schemas omit `type:` and rely on $ref / oneOf — default safe.
	return "string"
}

// defaultFromSchema returns a clone of the schema's `default:` if it's a
// primitive that matches a registry flag type. Anything weird (objects,
// arrays of objects) is dropped so the YAML stays clean.
func defaultFromSchema(s *openAPISchema) any {
	if s == nil || s.Default == nil {
		return nil
	}
	switch v := s.Default.(type) {
	case string, int, int64, float64, bool:
		return v
	}
	return nil
}

func schemaDesc(s *openAPISchema) string {
	if s == nil {
		return ""
	}
	return s.Description
}

// trimDesc squashes multi-line descriptions to a single line and clips them
// to ~120 chars so the synthesized YAML stays readable. The curator can
// always elaborate via help_text. Non-printable runes are dropped so yaml.v3
// emits a normal scalar instead of falling back to !!binary.
func trimDesc(d string) string {
	d = strings.TrimSpace(d)
	if d == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(d))
	for _, r := range d {
		if r == '\t' || r == '\n' || r == '\r' {
			b.WriteByte(' ')
			continue
		}
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	d = strings.Join(strings.Fields(b.String()), " ")
	if len(d) > 120 {
		d = d[:117] + "..."
	}
	return d
}

// sortFlags places required flags first, then alphabetically by name. Stable
// output keeps regenerated YAML diffs minimal.
func sortFlags(flags []registry.Flag) {
	sort.SliceStable(flags, func(i, j int) bool {
		if flags[i].Required != flags[j].Required {
			return flags[i].Required
		}
		return flags[i].Name < flags[j].Name
	})
}
