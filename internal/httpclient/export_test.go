package httpclient

import "net/http"

// NewForTest returns a Client wired to an arbitrary base URL (typically an
// httptest.Server URL). It's a thin wrapper over New that sets Options.BaseURL
// and survives as a test-only helper purely for readability.
func NewForTest(base string, opts Options) (*Client, error) {
	opts.BaseURL = base
	return New(opts)
}

// WithTransport swaps the underlying http.RoundTripper for failure injection.
func (c *Client) WithTransport(rt http.RoundTripper) {
	c.httpClient.Transport = rt
}

// DisableBackoff turns retry sleeps into no-ops. Without this, each retry
// test would wait the full 500ms→1s schedule.
func (c *Client) DisableBackoff() {
	c.noBackoff = true
}
