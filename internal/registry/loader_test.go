package registry

import (
	"strings"
	"testing"
	"testing/fstest"
)

// newTestFS builds an in-memory registry FS for loadFrom.
func newTestFS(files map[string]string) fstest.MapFS {
	out := fstest.MapFS{}
	for name, body := range files {
		out[name] = &fstest.MapFile{Data: []byte(body)}
	}
	return out
}

func TestLoadFrom_EmptyAndPlaceholder(t *testing.T) {
	cases := map[string]fstest.MapFS{
		"no files": newTestFS(nil),
		"placeholder.yaml": newTestFS(map[string]string{
			"placeholder.yaml": "# just a comment\n\n# another\n",
		}),
		"empty file": newTestFS(map[string]string{
			"empty.yaml": "",
		}),
	}
	for name, fs := range cases {
		t.Run(name, func(t *testing.T) {
			reg, err := loadFrom(fs)
			if err != nil {
				t.Fatalf("loadFrom: %v", err)
			}
			if got := len(reg.Entries); got != 0 {
				t.Fatalf("want 0 entries, got %d", got)
			}
		})
	}
}

func TestLoadFrom_SingleEntry(t *testing.T) {
	fs := newTestFS(map[string]string{
		"serp.yaml": `
entry:
  category: serp
  subcommand: [google, organic, live]
  path: serp/google/organic/live/regular
  method: POST
  mode: live
  description: Google organic SERP
  credit_cost: $0.002 per call
  example: dfseo serp google organic live --keyword pizza
  flags:
    - name: keyword
      short: k
      type: string
      required: true
      help: keyword to search
    - name: depth
      type: int
      default: 10
      help: result depth
`,
	})
	reg, err := loadFrom(fs)
	if err != nil {
		t.Fatalf("loadFrom: %v", err)
	}
	if len(reg.Entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(reg.Entries))
	}
	e := reg.Entries[0]
	if e.Category != "serp" || e.Method != "POST" || e.Mode != "live" {
		t.Errorf("unexpected entry: %+v", e)
	}
	if len(e.Flags) != 2 {
		t.Fatalf("want 2 flags, got %d", len(e.Flags))
	}
	if e.Flags[0].Name != "keyword" || !e.Flags[0].Required {
		t.Errorf("flag[0] wrong: %+v", e.Flags[0])
	}
}

func TestLoadFrom_EntriesPlural(t *testing.T) {
	fs := newTestFS(map[string]string{
		"labs.yaml": `
entries:
  - category: labs
    subcommand: [google, keyword-ideas]
    path: dataforseo_labs/google/keyword_ideas/live
    method: POST
    mode: live
    description: Keyword ideas
  - category: labs
    subcommand: [google, related-keywords]
    path: dataforseo_labs/google/related_keywords/live
    method: POST
    mode: live
    description: Related keywords
`,
	})
	reg, err := loadFrom(fs)
	if err != nil {
		t.Fatalf("loadFrom: %v", err)
	}
	if len(reg.Entries) != 2 {
		t.Fatalf("want 2 entries, got %d", len(reg.Entries))
	}
}

func TestLoadFrom_DuplicatePath(t *testing.T) {
	fs := newTestFS(map[string]string{
		"a.yaml": `
entry:
  category: serp
  subcommand: [a]
  path: serp/foo
  method: POST
  mode: live
  description: A
`,
		"b.yaml": `
entry:
  category: serp
  subcommand: [b]
  path: serp/foo
  method: POST
  mode: live
  description: B
`,
	})
	_, err := loadFrom(fs)
	if err == nil || !strings.Contains(err.Error(), "duplicate path") {
		t.Fatalf("want duplicate-path error, got %v", err)
	}
}

func TestLoadFrom_MissingMode(t *testing.T) {
	fs := newTestFS(map[string]string{
		"x.yaml": `
entry:
  category: serp
  subcommand: [x]
  path: serp/x
  method: POST
  description: X
`,
	})
	_, err := loadFrom(fs)
	if err == nil || !strings.Contains(err.Error(), "missing `mode`") {
		t.Fatalf("want missing-mode error, got %v", err)
	}
}

func TestLoadFrom_InvalidMode(t *testing.T) {
	fs := newTestFS(map[string]string{
		"x.yaml": `
entry:
  category: serp
  subcommand: [x]
  path: serp/x
  method: POST
  mode: async
  description: X
`,
	})
	_, err := loadFrom(fs)
	if err == nil || !strings.Contains(err.Error(), "invalid mode") {
		t.Fatalf("want invalid-mode error, got %v", err)
	}
}

func TestLoadFrom_MissingRequiredFields(t *testing.T) {
	cases := map[string]string{
		"missing path": `
entry:
  category: serp
  subcommand: [x]
  method: POST
  mode: live
  description: X
`,
		"missing category": `
entry:
  subcommand: [x]
  path: serp/x
  method: POST
  mode: live
  description: X
`,
		"missing method": `
entry:
  category: serp
  subcommand: [x]
  path: serp/x
  mode: live
  description: X
`,
		"no subcommand": `
entry:
  category: serp
  path: serp/x
  method: POST
  mode: live
  description: X
`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			fs := newTestFS(map[string]string{"e.yaml": body})
			if _, err := loadFrom(fs); err == nil {
				t.Fatalf("want error for %s", name)
			}
		})
	}
}

func TestLoadFrom_ResponseSampleRef(t *testing.T) {
	fs := newTestFS(map[string]string{
		"serp.yaml": `
entry:
  category: serp
  subcommand: [g]
  path: serp/g
  method: POST
  mode: live
  description: G
  response_sample_ref: samples/serp.json
`,
		"samples/serp.json": `{"ok": true, "items": []}`,
	})
	reg, err := loadFrom(fs)
	if err != nil {
		t.Fatalf("loadFrom: %v", err)
	}
	if len(reg.Entries) != 1 {
		t.Fatalf("want 1 entry")
	}
	if !strings.Contains(reg.Entries[0].ResponseSample, "ok") {
		t.Fatalf("ref not inlined: %q", reg.Entries[0].ResponseSample)
	}
}

func TestLoadFrom_FlagTypeNormalization(t *testing.T) {
	fs := newTestFS(map[string]string{
		"x.yaml": `
entry:
  category: serp
  subcommand: [x]
  path: serp/x
  method: POST
  mode: live
  description: X
  flags:
    - name: items
      type: stringslice
    - name: default_type
`,
	})
	reg, err := loadFrom(fs)
	if err != nil {
		t.Fatalf("loadFrom: %v", err)
	}
	if reg.Entries[0].Flags[0].Type != "stringSlice" {
		t.Errorf("want stringSlice, got %q", reg.Entries[0].Flags[0].Type)
	}
	if reg.Entries[0].Flags[1].Type != "string" {
		t.Errorf("want default string, got %q", reg.Entries[0].Flags[1].Type)
	}
}

func TestLoadFrom_InvalidFlagType(t *testing.T) {
	fs := newTestFS(map[string]string{
		"x.yaml": `
entry:
  category: serp
  subcommand: [x]
  path: serp/x
  method: POST
  mode: live
  description: X
  flags:
    - name: weird
      type: weird
`,
	})
	_, err := loadFrom(fs)
	if err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("want unsupported-type error, got %v", err)
	}
}

// Load (unexported-FS path) sanity check: the embedded FS at least loads.
// This guards against a future change to registry/*.yaml that would reject
// parse.
func TestLoad_EmbeddedSucceeds(t *testing.T) {
	reg, err := Load()
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}
	// Placeholder-only is expected today; categories will add entries later.
	if reg == nil {
		t.Fatal("nil registry")
	}
}
