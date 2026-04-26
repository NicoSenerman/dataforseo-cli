package format

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestEncodeJSON_Pretty(t *testing.T) {
	v := map[string]any{"a": 1, "b": "hello"}
	out, err := EncodeJSON(v)
	if err != nil {
		t.Fatal(err)
	}
	// Must be valid JSON round-trippable and must contain the 2-space indent.
	var back map[string]any
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("output not valid JSON: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "\n  ") {
		t.Fatalf("expected 2-space indent, got:\n%s", out)
	}
}

func TestEncodeTOON_Smoke(t *testing.T) {
	v := map[string]any{
		"items": []any{
			map[string]any{"title": "a", "url": "u1"},
			map[string]any{"title": "b", "url": "u2"},
		},
	}
	out, err := EncodeTOON(v)
	if err != nil {
		t.Fatal(err)
	}
	// Golden fixture: toon-go emits tabular form for uniform lists.
	want := "items[2]{title,url}:\n  a,u1\n  b,u2\n"
	if string(out) != want {
		t.Fatalf("TOON mismatch:\nwant:\n%s\ngot:\n%s", want, out)
	}
}

func TestEncodeTable_Basic(t *testing.T) {
	v := []any{
		map[string]any{"title": "Alpha", "url": "https://a"},
		map[string]any{"title": "Beta", "url": "https://b"},
	}
	out, err := EncodeTable(v)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	// Header line must contain both column names (ordering is first-seen).
	if !strings.Contains(s, "title") || !strings.Contains(s, "url") {
		t.Fatalf("headers missing:\n%s", s)
	}
	if !strings.Contains(s, "Alpha") || !strings.Contains(s, "https://b") {
		t.Fatalf("row data missing:\n%s", s)
	}
	// Rows are newline-terminated; we expect header + 2 data rows + trailing \n.
	if n := strings.Count(s, "\n"); n != 3 {
		t.Fatalf("expected 3 newlines, got %d:\n%s", n, s)
	}
}

func TestEncodeTable_NotTabular(t *testing.T) {
	cases := []any{
		map[string]any{"a": 1},  // not a list
		[]any{1, 2, 3},          // list of scalars
		[]any{[]any{1}, []any{2}}, // list of lists
	}
	for _, c := range cases {
		_, err := EncodeTable(c)
		if !errors.Is(err, ErrNotTabular) {
			t.Fatalf("expected ErrNotTabular, got %v for %v", err, c)
		}
	}
}

func TestEncodeTable_EmptyList(t *testing.T) {
	out, err := EncodeTable([]any{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 0 {
		t.Fatalf("expected empty bytes, got %q", out)
	}
}

func TestEncodeTable_ComplexCells(t *testing.T) {
	v := []any{
		map[string]any{"name": "x", "meta": map[string]any{"k": "v"}, "tags": []any{1, 2}},
	}
	out, err := EncodeTable(v)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "<obj>") || !strings.Contains(s, "<list>") {
		t.Fatalf("expected <obj>/<list> placeholders, got:\n%s", s)
	}
}
