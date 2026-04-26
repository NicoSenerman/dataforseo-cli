package batch

import (
	"reflect"
	"testing"
)

// TestChunk_Basic covers the common cases: exact multiples, ragged tails,
// single chunk, empty input.
func TestChunk_Basic(t *testing.T) {
	cases := []struct {
		name  string
		items []string
		size  int
		want  [][]string
	}{
		{
			name:  "exact multiple",
			items: []string{"a", "b", "c", "d"},
			size:  2,
			want:  [][]string{{"a", "b"}, {"c", "d"}},
		},
		{
			name:  "ragged tail",
			items: []string{"a", "b", "c", "d", "e"},
			size:  2,
			want:  [][]string{{"a", "b"}, {"c", "d"}, {"e"}},
		},
		{
			name:  "single chunk smaller than size",
			items: []string{"a", "b"},
			size:  5,
			want:  [][]string{{"a", "b"}},
		},
		{
			name:  "single chunk equals size",
			items: []string{"a", "b", "c"},
			size:  3,
			want:  [][]string{{"a", "b", "c"}},
		},
		{
			name:  "empty input",
			items: []string{},
			size:  3,
			want:  nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Chunk(tc.items, tc.size)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestChunk_DefaultSize confirms that size <= 0 falls back to the package
// default (100) rather than panicking or producing one giant chunk.
func TestChunk_DefaultSize(t *testing.T) {
	items := make([]string, 250)
	for i := range items {
		items[i] = "x"
	}
	got := Chunk(items, 0)
	if len(got) != 3 {
		t.Fatalf("expected 3 chunks at default size 100, got %d", len(got))
	}
	if len(got[0]) != 100 || len(got[1]) != 100 || len(got[2]) != 50 {
		t.Errorf("chunk sizes = %d/%d/%d, want 100/100/50",
			len(got[0]), len(got[1]), len(got[2]))
	}
}

// TestCountChunks mirrors Chunk's behavior without allocating. Used by
// --dry-run to print the API call count.
func TestCountChunks(t *testing.T) {
	cases := []struct {
		items, size, want int
	}{
		{0, 100, 0},
		{1, 100, 1},
		{100, 100, 1},
		{101, 100, 2},
		{250, 100, 3},
		{250, 0, 3},  // 0 size → default 100
		{250, -1, 3}, // negative size → default
	}
	for _, tc := range cases {
		got := CountChunks(tc.items, tc.size)
		if got != tc.want {
			t.Errorf("CountChunks(%d, %d) = %d, want %d", tc.items, tc.size, got, tc.want)
		}
	}
}
