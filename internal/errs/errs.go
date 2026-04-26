// Package errs defines the canonical error model for the dfseo CLI.
// The shape on the wire is stable (FR-044); exit codes map 1:1 to Kind (FR-045).
package errs

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Kind classifies an error and doubles as the process exit code (FR-045).
type Kind int

const (
	KindUsage        Kind = 1 // usage / flag error
	KindAuth         Kind = 2 // authentication failure
	KindAPI          Kind = 3 // API-returned error (status_code >= 40000)
	KindFilter       Kind = 4 // filter / parse error
	KindPartialBatch Kind = 5 // partial batch failure
	KindNetwork      Kind = 6 // network / timeout
	KindFS           Kind = 7 // cache / filesystem error
)

// Error is the structured CLI error. The exported JSON shape is frozen by FR-044.
// Kind is internal routing only and must not leak into the serialized form.
type Error struct {
	Ok            bool   // always false; serialized first for LLM-friendly shape
	Kind          Kind   // internal, not serialized
	StatusCode    int    // DataForSEO code when applicable, else 0
	StatusMessage string
	Hint          string
	Endpoint      string
	Cached        bool
	Details       any // marshaled as-is; optional
}

// Error returns a short one-liner suitable for logs.
func (e *Error) Error() string {
	return fmt.Sprintf("%s (status_code=%d)", e.StatusMessage, e.StatusCode)
}

// publicError mirrors the FR-044 shape. Field order here is the JSON key order.
type publicError struct {
	Ok            bool   `json:"ok"`
	StatusCode    int    `json:"status_code"`
	StatusMessage string `json:"status_message"`
	Hint          string `json:"hint"`
	Endpoint      string `json:"endpoint"`
	Cached        bool   `json:"cached"`
	Details       any    `json:"details,omitempty"`
}

// MarshalJSON emits the FR-044 public shape with `ok: false` as the first key.
func (e *Error) MarshalJSON() ([]byte, error) {
	return json.Marshal(publicError{
		Ok:            false,
		StatusCode:    e.StatusCode,
		StatusMessage: e.StatusMessage,
		Hint:          e.Hint,
		Endpoint:      e.Endpoint,
		Cached:        e.Cached,
		Details:       e.Details,
	})
}

// NewUsage builds a usage / flag error (exit 1).
func NewUsage(msg string) *Error {
	return &Error{Kind: KindUsage, StatusMessage: msg, Hint: HintFor(0)}
}

// NewAuth builds an authentication error (exit 2).
func NewAuth(status int, msg string) *Error {
	return &Error{Kind: KindAuth, StatusCode: status, StatusMessage: msg, Hint: HintFor(status)}
}

// NewAPI builds an API-returned error (exit 3).
func NewAPI(status int, msg, endpoint string) *Error {
	return &Error{Kind: KindAPI, StatusCode: status, StatusMessage: msg, Endpoint: endpoint, Hint: HintFor(status)}
}

// NewFilter builds a filter / parse error (exit 4).
func NewFilter(msg string) *Error {
	return &Error{Kind: KindFilter, StatusMessage: msg}
}

// NewPartialBatch builds a partial-batch-failure error (exit 5).
func NewPartialBatch(msg string, details any) *Error {
	return &Error{Kind: KindPartialBatch, StatusMessage: msg, Details: details}
}

// NewNetwork builds a network / timeout error (exit 6).
func NewNetwork(msg string) *Error {
	return &Error{Kind: KindNetwork, StatusMessage: msg}
}

// NewFS builds a cache / filesystem error (exit 7).
func NewFS(msg string) *Error {
	return &Error{Kind: KindFS, StatusMessage: msg}
}

// ExitCode returns the process exit code for an error. nil → 0; unclassified → 1.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	if e, ok := AsDfseoError(err); ok {
		return int(e.Kind)
	}
	return int(KindUsage)
}

// AsDfseoError unwraps err into *Error via errors.As.
func AsDfseoError(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}
