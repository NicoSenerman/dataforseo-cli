package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// TestTelemetry_EmitFormat asserts the FR-017 wire-format. The line is
// human-eyeballed during dev so a regression here means a UX papercut for
// every interactive run.
func TestTelemetry_EmitFormat(t *testing.T) {
	cases := []struct {
		name string
		in   Telemetry
		want string
	}{
		{
			"hit-with-age",
			Telemetry{CacheStatus: "hit", Age: 2*time.Hour + 12*time.Minute, OutputBytes: 720, Credits: 0},
			"[dfseo] cache=hit age=2h12m0s tokens~=180 credits=0\n",
		},
		{
			"miss-no-age",
			Telemetry{CacheStatus: "miss", Age: 0, OutputBytes: 100, Credits: 1},
			"[dfseo] cache=miss age=0s tokens~=25 credits=1\n",
		},
		{
			"empty-defaults-to-miss",
			Telemetry{},
			"[dfseo] cache=miss age=0s tokens~=0 credits=0\n",
		},
		{
			"sub-second-rounds-to-zero",
			Telemetry{CacheStatus: "hit", Age: 250 * time.Millisecond, OutputBytes: 4},
			"[dfseo] cache=hit age=0s tokens~=1 credits=0\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			if _, err := c.in.Emit(&buf); err != nil {
				t.Fatalf("Emit: %v", err)
			}
			if buf.String() != c.want {
				t.Errorf("got %q, want %q", buf.String(), c.want)
			}
		})
	}
}

// TestTelemetry_ShouldEmit_StatsForcesEmit asserts --stats wins regardless of
// where stderr points. The TTY branch is covered by an interactive smoke test;
// here we lock in the deterministic half.
func TestTelemetry_ShouldEmit_StatsForcesEmit(t *testing.T) {
	var t1 Telemetry
	if !t1.ShouldEmit(&bytes.Buffer{}, true) {
		t.Fatal("--stats=true should force emit even on non-TTY")
	}
	if t1.ShouldEmit(&bytes.Buffer{}, false) {
		t.Fatal("non-TTY without --stats should NOT emit")
	}
}

// TestRecordTelemetry_RoundTrip ensures the global slot survives a
// Record→Emit cycle. The bug we want to catch: pointer aliasing causing the
// emitted line to reflect a later mutation.
func TestRecordTelemetry_RoundTrip(t *testing.T) {
	LastTelemetry = nil
	defer func() { LastTelemetry = nil }()

	src := Telemetry{CacheStatus: "hit", OutputBytes: 8}
	RecordTelemetry(src)
	src.CacheStatus = "off" // mutate after record — must not leak

	if LastTelemetry == nil {
		t.Fatal("RecordTelemetry should populate LastTelemetry")
	}
	if LastTelemetry.CacheStatus != "hit" {
		t.Fatalf("post-record mutation leaked: got %q", LastTelemetry.CacheStatus)
	}

	var buf bytes.Buffer
	if _, err := LastTelemetry.Emit(&buf); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if !strings.Contains(buf.String(), "cache=hit") {
		t.Fatalf("emit lost the recorded value: %s", buf.String())
	}
}
