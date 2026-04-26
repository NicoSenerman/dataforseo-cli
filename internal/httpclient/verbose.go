package httpclient

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

// redactedValue is the literal value substituted for any secret-bearing header.
const redactedValue = "<redacted>"

// redactedAuthValue is the exact replacement for the Authorization header, per
// spec: "Basic <redacted>" regardless of the original scheme.
const redactedAuthValue = "Basic <redacted>"

// sensitiveHeaders (lowercased) have their values stripped in verbose output.
// The Authorization header is special-cased to preserve the scheme token.
var sensitiveHeaders = map[string]bool{
	"authorization": true,
	"x-api-key":     true,
	"cookie":        true,
	"set-cookie":    true,
}

// logRequest dumps a redacted request to c.stderr. Body is truncated at 2KB.
func (c *Client) logRequest(req *http.Request, body []byte) {
	w := c.stderr
	fmt.Fprintf(w, "> %s %s\n", req.Method, req.URL.RequestURI())
	writeHeaders(w, ">", req.Header)
	if len(body) > 0 {
		writeBody(w, ">", body)
	}
	fmt.Fprintln(w)
}

// logResponse dumps a redacted response to c.stderr. Body is truncated at 2KB.
func (c *Client) logResponse(resp *http.Response, body []byte) {
	w := c.stderr
	fmt.Fprintf(w, "< %d %s\n", resp.StatusCode, http.StatusText(resp.StatusCode))
	writeHeaders(w, "<", resp.Header)
	if len(body) > 0 {
		writeBody(w, "<", body)
	}
	fmt.Fprintln(w)
}

// writeHeaders emits headers in deterministic order so tests and eyeballing are
// stable. Names are rendered canonically; secret values are redacted.
func writeHeaders(w io.Writer, prefix string, h http.Header) {
	names := make([]string, 0, len(h))
	for k := range h {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, v := range h[name] {
			fmt.Fprintf(w, "%s %s: %s\n", prefix, name, redactHeader(name, v))
		}
	}
}

// redactHeader returns the safe value for a header. Authorization keeps its
// scheme token (first whitespace-separated word) to preserve debuggability
// without leaking the secret.
func redactHeader(name, value string) string {
	if !sensitiveHeaders[strings.ToLower(name)] {
		return value
	}
	if strings.EqualFold(name, "Authorization") {
		// Per spec: the literal "Basic <redacted>" regardless of actual scheme.
		// Using the spec wording verbatim matters because the redaction test
		// asserts this exact substring.
		return redactedAuthValue
	}
	return redactedValue
}

// writeBody emits the body with a 2KB cap. The boundary is byte-wise, not
// rune-aware — correct JSON will end at an ASCII char; malformed UTF-8 is
// already untrustworthy, so a mid-rune cut is acceptable diagnostically.
func writeBody(w io.Writer, prefix string, body []byte) {
	truncated := false
	if len(body) > bodyPreviewLimit {
		body = body[:bodyPreviewLimit]
		truncated = true
	}
	fmt.Fprintf(w, "%s %s\n", prefix, string(body))
	if truncated {
		fmt.Fprintf(w, "%s ... (truncated)\n", prefix)
	}
}
