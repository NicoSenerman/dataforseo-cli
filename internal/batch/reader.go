// Package batch implements the FR-028..FR-031 batch input pipeline used by
// synthesized commands that take a list of targets/keywords/etc.
//
// The package has four orthogonal pieces:
//
//   - reader.go  : parses items from a file path or stdin (.txt/.csv/.json
//     by extension; otherwise sniffs the contents).
//   - chunker.go : splits a flat []string into batches of N.
//   - executor.go: runs chunks through a per-chunk function with bounded
//     concurrency (errgroup + semaphore), returning successes and the
//     structured error list for failures.
//   - merger.go  : concatenates the result[] arrays from per-chunk DataForSEO
//     envelopes into a single envelope-shaped response.
//
// Nothing in this package knows about cobra, registry, or httpclient — the
// synthesizer in internal/registry wires those together.
package batch

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
)

// Format names a content-detection result for items input.
type Format string

// Recognized formats.
const (
	FormatTXT  Format = "txt"
	FormatCSV  Format = "csv"
	FormatJSON Format = "json"
)

// utf8BOM is the byte-order-mark that text-mode editors sometimes prepend to
// .txt/.csv files saved on Windows. We strip it before parsing so a stray BOM
// doesn't sneak into the first item.
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// ReadFile reads items from path. The format is detected by extension first
// (.txt, .csv, .json); when the extension is unrecognized or absent, the
// contents are sniffed (FR-028 fallback rule).
//
// Returns *errs.Error so the caller can route the failure through the
// structured error pipeline. An empty file returns ([], nil) rather than an
// error — the caller decides whether zero items is a usage error.
func ReadFile(path string) ([]string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errs.NewUsage("--file path is empty")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errs.NewUsage(fmt.Sprintf("--file %q does not exist", path))
		}
		return nil, errs.NewFS(fmt.Sprintf("read --file %q: %v", path, err))
	}
	return parseBytes(data, formatFromPath(path))
}

// ReadAll reads from r, sniffs the format from contents (no path hint), and
// parses items. Used for stdin piping (FR-029) where the source has no
// extension to lean on.
func ReadAll(r io.Reader) ([]string, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, errs.NewFS(fmt.Sprintf("read stdin: %v", err))
	}
	return parseBytes(data, "")
}

// parseBytes is the shared routing function. hint may be one of FormatTXT,
// FormatCSV, FormatJSON, or "" (sniff). On a hint mismatch (e.g. .json file
// with newline-delimited content) parseBytes does NOT silently fall through;
// the user told us the format, we honor it.
func parseBytes(data []byte, hint Format) ([]string, error) {
	data = stripBOM(data)
	if len(bytes.TrimSpace(data)) == 0 {
		return []string{}, nil
	}
	if !utf8.Valid(data) {
		return nil, errs.NewUsage("input is not valid UTF-8")
	}
	switch hint {
	case FormatTXT:
		return parseTXT(data)
	case FormatCSV:
		return parseCSV(data)
	case FormatJSON:
		return parseJSON(data)
	}
	// Sniff: JSON wins when the first non-whitespace byte is `[` or `{`.
	// Bare `{` is always rejected because parseJSON only accepts top-level
	// arrays — but we still route there so the user gets the JSON-shaped
	// error message ("must be an array") instead of having the line silently
	// land in a TXT-style item list.
	//
	// Otherwise we look at the first content line to pick CSV vs newline-
	// delimited. "Quote-or-comma on the first line" is the working CSV
	// heuristic — txt files with bare values dodge it cleanly because they
	// contain neither.
	first := firstNonWS(data)
	switch first {
	case '[', '{':
		return parseJSON(data)
	case '"':
		return parseCSV(data)
	}
	if firstLineHasComma(data) {
		return parseCSV(data)
	}
	return parseTXT(data)
}

// formatFromPath maps a file extension to a Format. Unknown extensions return
// "" so the caller falls through to content sniffing.
func formatFromPath(path string) Format {
	switch {
	case strings.HasSuffix(strings.ToLower(path), ".txt"):
		return FormatTXT
	case strings.HasSuffix(strings.ToLower(path), ".csv"):
		return FormatCSV
	case strings.HasSuffix(strings.ToLower(path), ".json"):
		return FormatJSON
	}
	return ""
}

// parseTXT handles newline-delimited values. Empty lines and lines starting
// with `#` (comments) are dropped. Each surviving line is trimmed of
// surrounding whitespace, including a trailing CR for CRLF inputs.
func parseTXT(data []byte) ([]string, error) {
	out := make([]string, 0)
	scan := bufio.NewScanner(bytes.NewReader(data))
	// Allow long lines (DataForSEO targets are usually short URLs but a CSV
	// row dropped into a .txt could legitimately exceed the default 64KB).
	scan.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scan.Scan() {
		line := strings.TrimRight(scan.Text(), "\r")
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	if err := scan.Err(); err != nil {
		return nil, errs.NewUsage(fmt.Sprintf("read txt: %v", err))
	}
	return out, nil
}

// parseCSV reads the first column of every record as the item value. Empty
// records are skipped. We don't enforce a header row — DataForSEO's batch
// inputs are flat lists, so every row is data.
func parseCSV(data []byte) ([]string, error) {
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1 // tolerate ragged rows
	r.TrimLeadingSpace = true
	out := make([]string, 0)
	for {
		row, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errs.NewUsage(fmt.Sprintf("parse csv: %v", err))
		}
		if len(row) == 0 {
			continue
		}
		v := strings.TrimSpace(row[0])
		if v == "" {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// parseJSON handles two shapes:
//   - a top-level array of strings (the canonical case, FR-028);
//   - a top-level array of objects, in which case we pick the first string
//     value of each object and use that. Non-string-leaf items error out.
//
// We deliberately reject JSON-line input (one object per line) — that's
// ambiguous against newline-delimited TXT once the curly braces are stripped,
// and ambiguous formats are exactly what FR-028 detection avoids.
func parseJSON(data []byte) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, errs.NewUsage(fmt.Sprintf("parse json: %v", err))
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, errs.NewUsage("json input must be an array of strings")
	}
	out := make([]string, 0, len(arr))
	for i, el := range arr {
		switch t := el.(type) {
		case string:
			s := strings.TrimSpace(t)
			if s == "" {
				continue
			}
			out = append(out, s)
		case json.Number:
			out = append(out, t.String())
		default:
			return nil, errs.NewUsage(fmt.Sprintf(
				"json input element %d must be a string, got %T", i, el))
		}
	}
	return out, nil
}

// stripBOM removes a leading UTF-8 BOM, if present.
func stripBOM(data []byte) []byte {
	if bytes.HasPrefix(data, utf8BOM) {
		return data[len(utf8BOM):]
	}
	return data
}

// firstNonWS returns the first non-whitespace byte of data, or 0 if data is
// entirely whitespace. Whitespace = space, tab, CR, LF.
func firstNonWS(data []byte) byte {
	for _, b := range data {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		}
		return b
	}
	return 0
}

// firstLineHasComma is part of the CSV-vs-TXT heuristic: a comma in the first
// content line is a strong CSV signal because plain newline-delimited targets
// rarely contain commas (URLs, domains, keywords). Lines starting with `#`
// are comments and skipped.
func firstLineHasComma(data []byte) bool {
	scan := bufio.NewScanner(bytes.NewReader(data))
	for scan.Scan() {
		line := strings.TrimSpace(scan.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return strings.Contains(line, ",")
	}
	return false
}
