package sandboxid

import (
	"strings"
	"testing"
)

func TestNewParseRoundTrip(t *testing.T) {
	ks := KeySegment("aiassist-a", "secret")
	ws, ok := WorkerShortID("default-k3f9x9k3m2ab")
	if !ok || ws != "k3f9x9k3m2ab" || ks != "aiassist-a" {
		t.Fatalf("segments %q %q %v", ks, ws, ok)
	}
	s, err := New(ks, ws)
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != MaxLen || !strings.HasPrefix(s, "aiassist-a-k3f9x9k3m2ab-") {
		t.Fatalf("id %q", s)
	}
	id, err := Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	if id.KeySegment != ks || id.WorkerShortID != ws || id.String() != s {
		t.Fatalf("round trip mismatch: %+v vs %q", id, s)
	}
}

func TestKeySegment(t *testing.T) {
	for name, want := range map[string]string{
		"aiassist-a":        "aiassist-a",
		"AI Assist_Team-01": "ai-assist", // lower case, invalid chars -> "-", 10 chars, no trailing "-"
		"e2e":               "e2e",
		"--x--":             "x",
	} {
		if got := KeySegment(name, "k"); got != want {
			t.Errorf("KeySegment(%q) = %q, want %q", name, got, want)
		}
	}
	h := KeySegment("", "some-key")
	if len(h) != KeySegmentMaxLen || h != KeySegment("中文", "some-key") || strings.Contains(h, "some") {
		t.Fatalf("hash fallback %q", h)
	}
}

func TestWorkerName(t *testing.T) {
	n, err := NewWorkerName("default")
	if err != nil {
		t.Fatal(err)
	}
	if ws, ok := WorkerShortID(n); !ok || n != "default-"+ws {
		t.Fatalf("name %q -> %q %v", n, ws, ok)
	}
	for _, bad := range []string{"worker-a", "default-rcwnl", "nodash", "default-K3F9X9K3M2AB"} {
		if _, ok := WorkerShortID(bad); ok {
			t.Errorf("WorkerShortID(%q) accepted", bad)
		}
	}
}

func TestNewIsRandom(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		s, err := New("abcd", "efghijklmnop")
		if err != nil {
			t.Fatal(err)
		}
		if seen[s] {
			t.Fatalf("duplicate id %q", s)
		}
		seen[s] = true
	}
}

func TestParseRejects(t *testing.T) {
	for _, s := range []string{
		"",
		"abcd-efghijklmnop",
		"abcd-efghijklmnop-0123456789ab-x",
		"ABCD-efghijklmnop-0123456789ab",
		"-ab-efghijklmnop-0123456789ab",
		"abcdefghijk-efghijklmnop-0123456789ab", // key segment > 10
		"abcd-efghij-0123456789ab",              // old 6-char worker segment
		"abcd-efghijklmnop-0123456789a_",
	} {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) succeeded, want error", s)
		}
	}
}
