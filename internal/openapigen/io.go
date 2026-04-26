package openapigen

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
	"gopkg.in/yaml.v3"
)

// priorFile captures everything we read from an existing /registry/<cat>.yaml.
// HeaderComment is the leading run of `#`-prefixed lines that sits above the
// first YAML key; we re-emit it verbatim so the file's table-of-contents-style
// banner survives regeneration.
type priorFile struct {
	HeaderComment string
	Entries       []registry.Entry
}

// readRegistryFile parses an existing /registry/<cat>.yaml into a priorFile.
// A missing file is not an error: the caller treats it as "no prior entries"
// and the generator creates the file fresh on write.
func readRegistryFile(path string) (priorFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return priorFile{}, nil
		}
		return priorFile{}, err
	}
	return parseRegistryBytes(data)
}

// parseRegistryBytes is the testable core of readRegistryFile.
func parseRegistryBytes(data []byte) (priorFile, error) {
	var pf priorFile
	pf.HeaderComment = extractHeaderComment(data)

	if isEffectivelyEmpty(data) {
		return pf, nil
	}

	// Loader for /registry/*.yaml expects a top-level `entries:` key (or a
	// single `entry:` shorthand). Reuse the same shape here.
	var doc struct {
		Entry   *registry.Entry  `yaml:"entry"`
		Entries []registry.Entry `yaml:"entries"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return pf, fmt.Errorf("yaml parse: %w", err)
	}
	if doc.Entry != nil {
		pf.Entries = append([]registry.Entry{*doc.Entry}, doc.Entries...)
	} else {
		pf.Entries = doc.Entries
	}
	return pf, nil
}

// encodeRegistryFile renders entries back to YAML. We prepend the captured
// header comment so the file's curator-authored banner stays put. Each entry
// is emitted with the registry struct tags, so the output schema matches
// what the runtime loader expects byte-for-byte.
func encodeRegistryFile(entries []registry.Entry, header string) ([]byte, error) {
	var buf bytes.Buffer
	if header != "" {
		buf.WriteString(header)
		// Ensure exactly one blank line between header and `entries:`.
		if !strings.HasSuffix(header, "\n\n") {
			if !strings.HasSuffix(header, "\n") {
				buf.WriteByte('\n')
			}
			buf.WriteByte('\n')
		}
	}

	doc := struct {
		Entries []registry.Entry `yaml:"entries"`
	}{Entries: entries}

	var node yaml.Node
	if err := node.Encode(doc); err != nil {
		return nil, err
	}
	forceSafeScalarStyle(&node)

	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&node); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// forceSafeScalarStyle walks a yaml.Node tree and forces double-quoted style
// on any string scalar that yaml.v3's heuristics would otherwise emit as a
// plain scalar that downstream parsers misread (typically "X: Y" where the
// embedded ": " gets re-parsed as a mapping). It also rewrites any !!binary
// scalar back to a plain string so the runtime loader (which doesn't expect
// binary descriptions) keeps working.
func forceSafeScalarStyle(n *yaml.Node) {
	if n == nil {
		return
	}
	if n.Kind == yaml.ScalarNode {
		if n.Tag == "!!binary" {
			n.Tag = "!!str"
		}
		if n.Tag == "" || n.Tag == "!!str" {
			if needsQuoting(n.Value) {
				n.Style = yaml.DoubleQuotedStyle
			}
		}
	}
	for _, c := range n.Content {
		forceSafeScalarStyle(c)
	}
}

// needsQuoting returns true when a plain-scalar emission would reparse as
// something other than the original string. Mirrors the yaml.v3 indicator
// rules conservatively.
func needsQuoting(s string) bool {
	if s == "" {
		return false
	}
	if strings.Contains(s, ": ") || strings.HasSuffix(s, ":") {
		return true
	}
	switch s[0] {
	case '!', '&', '*', '[', '{', '|', '>', '%', '@', '`', '#':
		return true
	}
	return false
}

// writeRegistryFile writes data atomically — write to a sibling tmp file and
// rename — so a crashed generator can never leave a half-written YAML behind.
func writeRegistryFile(path string, data []byte) error {
	dir := dirOf(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func dirOf(path string) string {
	idx := strings.LastIndexByte(path, '/')
	if idx < 0 {
		return ""
	}
	return path[:idx]
}

// extractHeaderComment grabs the leading run of `#` comment lines (and any
// purely-blank lines between them). Stops at the first non-comment, non-blank
// line. Always returns a string ending in "\n" if non-empty.
func extractHeaderComment(data []byte) string {
	var b strings.Builder
	for _, line := range strings.SplitAfter(string(data), "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			b.WriteString(line)
			continue
		}
		break
	}
	out := b.String()
	// Trim the file's outer trailing whitespace but keep the comment block
	// intact so we can re-emit it before `entries:`.
	out = strings.TrimRight(out, "\n")
	if out == "" {
		return ""
	}
	return out + "\n"
}

// isEffectivelyEmpty mirrors the runtime loader's helper: whitespace-and-
// comment files (e.g. placeholder.yaml) parse to zero entries cleanly.
func isEffectivelyEmpty(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		return false
	}
	return true
}
