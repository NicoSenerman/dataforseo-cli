// Package format encodes Go values into the CLI's three wire formats — TOON
// (FR-010, default), JSON (FR-011), and a plain-text table (FR-011).
//
// The package has no knowledge of the DataForSEO envelope or the filter
// pipeline; callers upstream (internal/pipeline) are responsible for picking
// the right root value and then handing it to one of the encoders here.
//
// TOON encoding is delegated to github.com/toon-format/toon-go, which is the
// reference implementation from the TOON authors. JSON uses encoding/json.
// Table is a minimal local implementation that handles the common
// list-of-objects shape and returns ErrNotTabular for anything else so the
// pipeline can fall back to JSON per FR-011.
package format

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	toon "github.com/toon-format/toon-go"
)

// ErrNotTabular signals that the value passed to EncodeTable does not fit the
// list-of-consistent-objects shape required for a table. Callers should fall
// back to another format.
var ErrNotTabular = errors.New("value is not a list of objects with a consistent shape")

// EncodeTOON renders v as TOON.
func EncodeTOON(v any) ([]byte, error) {
	s, err := toon.MarshalString(v)
	if err != nil {
		return nil, fmt.Errorf("toon encode: %w", err)
	}
	// toon-go does not always end with a newline; normalize for stdout.
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return []byte(s), nil
}

// EncodeJSON renders v as pretty-printed JSON with 2-space indent.
func EncodeJSON(v any) ([]byte, error) {
	buf := &bytes.Buffer{}
	enc := json.NewEncoder(buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("json encode: %w", err)
	}
	return buf.Bytes(), nil
}

// EncodeTable renders v as a simple aligned text table.
//
// Accepted shape: []any whose elements are all map[string]any. Columns are the
// union of keys observed in first-seen order (preserving order of first
// appearance across rows). Scalar cells are printed via fmt.Sprintf("%v", v);
// complex cells are rendered as "<obj>" or "<list>" so the table stays
// readable. Empty input is accepted and produces an empty string.
//
// Anything else (non-slice, slice of non-maps, heterogeneous shapes that yield
// zero common columns) returns ErrNotTabular so the pipeline can fall back to
// JSON per FR-011.
func EncodeTable(v any) ([]byte, error) {
	list, ok := v.([]any)
	if !ok {
		return nil, ErrNotTabular
	}
	if len(list) == 0 {
		return []byte{}, nil
	}
	// Collect columns in first-seen order, validate each row is an object.
	seen := make(map[string]struct{})
	cols := make([]string, 0)
	rows := make([]map[string]any, 0, len(list))
	for _, el := range list {
		m, ok := el.(map[string]any)
		if !ok {
			return nil, ErrNotTabular
		}
		rows = append(rows, m)
		// Sort each row's keys deterministically before adding novel ones so
		// repeated runs produce identical output regardless of Go's map-iter order.
		rowKeys := make([]string, 0, len(m))
		for k := range m {
			rowKeys = append(rowKeys, k)
		}
		sort.Strings(rowKeys)
		for _, k := range rowKeys {
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			cols = append(cols, k)
		}
	}
	if len(cols) == 0 {
		return nil, ErrNotTabular
	}
	// Build cells.
	cells := make([][]string, 0, len(rows)+1)
	cells = append(cells, append([]string(nil), cols...))
	for _, r := range rows {
		row := make([]string, len(cols))
		for i, c := range cols {
			row[i] = renderCell(r[c])
		}
		cells = append(cells, row)
	}
	// Compute column widths.
	widths := make([]int, len(cols))
	for _, row := range cells {
		for i, cell := range row {
			if w := displayWidth(cell); w > widths[i] {
				widths[i] = w
			}
		}
	}
	buf := &bytes.Buffer{}
	for _, row := range cells {
		for i, cell := range row {
			if i > 0 {
				buf.WriteString("  ")
			}
			buf.WriteString(cell)
			pad := widths[i] - displayWidth(cell)
			if i != len(row)-1 && pad > 0 {
				buf.WriteString(strings.Repeat(" ", pad))
			}
		}
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// renderCell turns a value into a single-line table cell.
func renderCell(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case map[string]any:
		return "<obj>"
	case []any:
		return "<list>"
	case string:
		return t
	case json.Number:
		return t.String()
	default:
		return fmt.Sprintf("%v", t)
	}
}

// displayWidth returns the visible width of s. Tabs and newlines inside a cell
// are treated as their byte width; the table is a simple text table, not a
// Unicode-correct ANSI table.
func displayWidth(s string) int {
	return len([]rune(s))
}
