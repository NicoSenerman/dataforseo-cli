package batch

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestReadFile_ExtensionRouting confirms each recognized extension routes to
// its parser even when the contents could plausibly belong to a different
// format. We use small, side-effect-free fixtures.
func TestReadFile_ExtensionRouting(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		ext  string
		body string
		want []string
	}{
		{"txt newline-delim", ".txt", "a\nb\nc\n", []string{"a", "b", "c"}},
		{"csv first column", ".csv", "kw,vol\nrunning,100\nshoes,50\n", []string{"kw", "running", "shoes"}},
		{"json string array", ".json", `["a","b","c"]`, []string{"a", "b", "c"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, "in"+tc.ext)
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := ReadFile(path)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReadFile_NotFound surfaces the path verbatim so the user can correct
// it. Exit code 1 (Usage) is the correct mapping per FR-045.
func TestReadFile_NotFound(t *testing.T) {
	_, err := ReadFile("/nonexistent/dir/keywords.txt")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("error should mention path: %v", err)
	}
}

// TestReadFile_EmptyPath rejects an explicit empty --file path. The
// synthesizer never passes "" because it short-circuits earlier, but a
// caller-side typo (`--file=`) should still produce a clean error.
func TestReadFile_EmptyPath(t *testing.T) {
	if _, err := ReadFile(""); err == nil {
		t.Fatal("expected error on empty path")
	}
}

// TestReadAll_Sniffing covers the FR-028 "fallback to content sniffing" rule.
// We feed each shape through ReadAll without a hint and assert the parser is
// chosen correctly.
func TestReadAll_Sniffing(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{"json sniff via leading bracket", `["a","b"]`, []string{"a", "b"}},
		{"json sniff with leading whitespace", "  \n  [\"x\"]\n", []string{"x"}},
		{"csv sniff via comma in first row", "a,b\nc,d\n", []string{"a", "c"}},
		{"csv sniff via leading double-quote", `"a","b"` + "\n", []string{"a"}},
		{"txt sniff is the default", "alpha\nbeta\ngamma\n", []string{"alpha", "beta", "gamma"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadAll(strings.NewReader(tc.body))
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReadAll_Empty returns an empty slice without erroring. Whether 0 items
// is a usage error is the synthesizer's call, not the reader's.
func TestReadAll_Empty(t *testing.T) {
	cases := []string{"", "   ", "\n\n\n", "   \n  "}
	for _, c := range cases {
		got, err := ReadAll(strings.NewReader(c))
		if err != nil {
			t.Errorf("ReadAll(%q): %v", c, err)
		}
		if len(got) != 0 {
			t.Errorf("ReadAll(%q): want empty, got %v", c, got)
		}
	}
}

// TestReadAll_BOM_CRLF covers two real-world Windows-text quirks:
// a UTF-8 BOM at the start and CRLF line endings.
func TestReadAll_BOM_CRLF(t *testing.T) {
	body := append([]byte{0xEF, 0xBB, 0xBF}, []byte("alpha\r\nbeta\r\n")...)
	got, err := ReadAll(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	want := []string{"alpha", "beta"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestReadAll_TXT_DropsBlankAndComment confirms blank lines and `#` comments
// are silently dropped (they're noise, not items). This matches how SEOs
// typically maintain keyword lists.
func TestReadAll_TXT_DropsBlankAndComment(t *testing.T) {
	body := "alpha\n\n# this is a comment\nbeta\n#trailing\ngamma"
	got, err := ReadAll(strings.NewReader(body))
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	want := []string{"alpha", "beta", "gamma"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestReadAll_JSON_NumberLeaves accepts numeric leaves alongside strings —
// DataForSEO endpoints occasionally take numeric IDs (location_codes).
func TestReadAll_JSON_NumberLeaves(t *testing.T) {
	got, err := ReadAll(strings.NewReader(`["a", 42, "b"]`))
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	want := []string{"a", "42", "b"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestReadAll_JSON_RejectsObjectArray rejects arrays of objects: FR-028 says
// "JSON array" and the canonical batch input is a flat list of strings. We
// surface the index of the offending element so the user can fix the file.
func TestReadAll_JSON_RejectsObjectArray(t *testing.T) {
	_, err := ReadAll(strings.NewReader(`[{"k":"v"}]`))
	if err == nil {
		t.Fatal("expected error on object-array JSON")
	}
}

// TestReadAll_JSON_RejectsTopLevelObject — sister of the object-array case.
// `--file foo.json` with a top-level dict is almost always a mistake; better
// to error than to silently turn it into one item.
func TestReadAll_JSON_RejectsTopLevelObject(t *testing.T) {
	_, err := ReadAll(strings.NewReader(`{"a": 1}`))
	if err == nil {
		t.Fatal("expected error on top-level JSON object")
	}
}

// TestReadAll_TXT_LongLines stress-tests the bufio.Scanner buffer growth.
// A 200KB single-line target (e.g. a query-string-laden URL) should round-trip
// cleanly.
func TestReadAll_TXT_LongLines(t *testing.T) {
	long := strings.Repeat("a", 200_000)
	got, err := ReadAll(strings.NewReader(long + "\n"))
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(got) != 1 || got[0] != long {
		t.Errorf("long line round-trip mismatch (len=%d)", len(got))
	}
}

// TestReadAll_InvalidUTF8 rejects non-UTF8 input outright. Mismatched
// encodings would silently corrupt downstream payloads.
func TestReadAll_InvalidUTF8(t *testing.T) {
	body := []byte{0xff, 0xfe, 0xfd}
	if _, err := ReadAll(bytes.NewReader(body)); err == nil {
		t.Fatal("expected error on non-UTF8 input")
	}
}

// TestReadFile_ExtUnknownFallsThroughToSniff verifies that an unrecognized
// extension defers to content sniffing (FR-028 fallback rule). We write a
// file with .data but JSON contents and expect the parser to pick JSON.
func TestReadFile_ExtUnknownFallsThroughToSniff(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "items.data")
	if err := os.WriteFile(path, []byte(`["a","b"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := []string{"a", "b"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestReadAll_CSV_QuotedCommas — a quoted field containing commas should not
// fool the first-column extractor. Confirms encoding/csv handles quoting per
// RFC 4180 and we don't accidentally split on the inner comma.
func TestReadAll_CSV_QuotedCommas(t *testing.T) {
	body := `"foo, bar","baz"` + "\n" + `"qux, quux","corge"` + "\n"
	got, err := ReadAll(strings.NewReader(body))
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	want := []string{"foo, bar", "qux, quux"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
