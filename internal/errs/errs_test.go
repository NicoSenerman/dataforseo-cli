package errs

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExitCodeMapsEveryKind(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{nil, 0},
		{NewUsage("bad flag"), 1},
		{NewAuth(40101, "unauthorized"), 2},
		{NewAPI(40202, "over limit", "/v3/foo"), 3},
		{NewFilter("bad jsonpath"), 4},
		{NewPartialBatch("2 of 10 failed", nil), 5},
		{NewNetwork("timeout"), 6},
		{NewFS("cache dir unwritable"), 7},
	}
	for _, c := range cases {
		if got := ExitCode(c.err); got != c.want {
			t.Errorf("ExitCode(%v) = %d, want %d", c.err, got, c.want)
		}
	}

	// Unclassified errors exit 1 (usage) so scripts still see non-zero.
	if got := ExitCode(errString("plain")); got != 1 {
		t.Errorf("ExitCode(plain) = %d, want 1", got)
	}
}

func TestHintForExactAndFamily(t *testing.T) {
	if got := HintFor(40101); !strings.Contains(got, "dfseo auth") {
		t.Errorf("exact 40101 hint missing: %q", got)
	}
	if got := HintFor(40199); !strings.Contains(got, "dfseo auth") {
		t.Errorf("family 401xx fallback failed for 40199: %q", got)
	}
	if got := HintFor(50500); !strings.Contains(got, "server error") {
		t.Errorf("5xx fallback failed for 50500: %q", got)
	}
	if got := HintFor(99999); got != "" {
		t.Errorf("unknown code should return empty, got %q", got)
	}
}

// TestHintFor_FamilyFallback_Matrix nails down the full family-representative
// table. Each row is an unseen code whose hint must come from the canonical
// family representative (e.g. 40275 → 40202 "daily limit"), plus the 5xx
// bucket and the explicit "no family" negative case (30000 has no entry in
// familyRepresentatives so it must return empty).
func TestHintFor_FamilyFallback_Matrix(t *testing.T) {
	cases := []struct {
		status      int
		wantSubstr  string // empty string = expect empty result
		description string
	}{
		{40155, "dfseo auth", "401xx family → 40101 rep"},
		{40275, "Daily limit", "402xx family → 40202 rep"},
		{42999, "Rate limit", "429xx family → 42900 rep"},
		{50300, "server error", "5xx bucket fallback"},
		{30000, "", "3xx has no family rep → empty"},
	}
	for _, c := range cases {
		got := HintFor(c.status)
		if c.wantSubstr == "" {
			if got != "" {
				t.Errorf("%s: HintFor(%d) = %q, want empty", c.description, c.status, got)
			}
			continue
		}
		if !strings.Contains(got, c.wantSubstr) {
			t.Errorf("%s: HintFor(%d) = %q, want substring %q",
				c.description, c.status, got, c.wantSubstr)
		}
	}
}

func TestMarshalJSONShape(t *testing.T) {
	e := NewAPI(40202, "over daily limit", "/v3/serp/google/organic/live/regular")
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(b)
	// ok:false must be the first key so the shape reads well in raw output.
	if !strings.HasPrefix(s, `{"ok":false,`) {
		t.Errorf("expected leading ok:false, got %s", s)
	}
	for _, key := range []string{`"status_code":40202`, `"status_message":"over daily limit"`, `"hint":`, `"endpoint":"/v3/serp/google/organic/live/regular"`, `"cached":false`} {
		if !strings.Contains(s, key) {
			t.Errorf("missing %s in %s", key, s)
		}
	}
	// Kind must not leak into the serialized form.
	if strings.Contains(s, `"Kind"`) || strings.Contains(s, `"kind"`) {
		t.Errorf("internal Kind leaked into JSON: %s", s)
	}
}

type errString string

func (e errString) Error() string { return string(e) }
