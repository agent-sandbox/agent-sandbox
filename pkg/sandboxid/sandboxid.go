// Package sandboxid generates and parses sandbox IDs:
//
//	<keySegment>-<workerShortID>-<rand>   e.g. aiassist-a-k3f9x9k3m2ab-0p9o8i7u6y5t
//
// keySegment is the API key's name (at most 10 chars of [a-z0-9-]; a hash
// of the key when it has none). It is for humans only and never used for
// authorization. workerShortID is the 12-char random suffix of the Worker
// Pod name (<pool>-<12 chars>, set by WorkerScaler), so the ID names its
// Worker: requests are routed without a lookup, and a person can tell
// which Worker a sandbox is on. See docs/sandbox-id.md.
package sandboxid

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
)

const (
	KeySegmentMaxLen = 10
	WorkerShortLen   = 12
	RandLen          = 12
	// MaxLen: 10 + 1 + 12 + 1 + 12. A Host route "<port>-<id>.<domain>"
	// stays within a DNS label's 63 chars.
	MaxLen = KeySegmentMaxLen + 1 + WorkerShortLen + 1 + RandLen

	alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
)

// ID is a parsed sandbox ID.
type ID struct {
	KeySegment    string
	WorkerShortID string
	Rand          string
}

func (id ID) String() string {
	return id.KeySegment + "-" + id.WorkerShortID + "-" + id.Rand
}

// KeySegment derives the key segment from the key's name: lower case,
// characters outside [a-z0-9] become "-", at most 10 chars, no leading or
// trailing "-". A key without a usable name gets 10 chars of a hash of the
// normalized key (never the key itself: IDs appear in URLs and logs).
func KeySegment(name, normalizedKey string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if strings.ContainsRune(alphabet, r) {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	seg := b.String()
	if len(seg) > KeySegmentMaxLen {
		seg = seg[:KeySegmentMaxLen]
	}
	seg = strings.Trim(seg, "-")
	if seg == "" {
		return hash36(normalizedKey, KeySegmentMaxLen)
	}
	return seg
}

// NewWorkerName returns a Worker Pod name: <pool>-<12 random chars>.
func NewWorkerName(pool string) (string, error) {
	r, err := random36(WorkerShortLen)
	if err != nil {
		return "", err
	}
	return pool + "-" + r, nil
}

// WorkerShortID returns the Worker segment of a Worker Pod name (the part
// after the last "-"), or false if the name does not end in 12 [a-z0-9].
// The suffix is random and never reused, so an old sandbox ID cannot be
// routed to a new Worker that happens to get the same name.
func WorkerShortID(podName string) (string, bool) {
	i := strings.LastIndexByte(podName, '-')
	if i < 0 {
		return "", false
	}
	s := podName[i+1:]
	if len(s) != WorkerShortLen || strings.Trim(s, alphabet) != "" {
		return "", false
	}
	return s, true
}

// New returns a new ID for the given segments.
func New(keySegment, workerShortID string) (string, error) {
	r, err := random36(RandLen)
	if err != nil {
		return "", err
	}
	id := ID{KeySegment: keySegment, WorkerShortID: workerShortID, Rand: r}
	if err := id.validate(); err != nil {
		return "", err
	}
	return id.String(), nil
}

// Parse splits and validates a sandbox ID. The key segment may contain
// "-", so the ID is split from the right.
func Parse(s string) (ID, error) {
	j := strings.LastIndexByte(s, '-')
	if j < 0 {
		return ID{}, fmt.Errorf("invalid sandbox id %q: want <key>-<worker>-<rand>", s)
	}
	i := strings.LastIndexByte(s[:j], '-')
	if i < 0 {
		return ID{}, fmt.Errorf("invalid sandbox id %q: want <key>-<worker>-<rand>", s)
	}
	id := ID{KeySegment: s[:i], WorkerShortID: s[i+1 : j], Rand: s[j+1:]}
	if err := id.validate(); err != nil {
		return ID{}, fmt.Errorf("invalid sandbox id %q: %w", s, err)
	}
	return id, nil
}

func (id ID) validate() error {
	k := id.KeySegment
	if k == "" || len(k) > KeySegmentMaxLen || strings.Trim(k, alphabet+"-") != "" || k[0] == '-' || k[len(k)-1] == '-' {
		return fmt.Errorf("key segment must be 1-%d chars of [a-z0-9-], not starting or ending with -", KeySegmentMaxLen)
	}
	for _, seg := range []struct {
		name, v string
		n       int
	}{
		{"workerShortID", id.WorkerShortID, WorkerShortLen},
		{"rand", id.Rand, RandLen},
	} {
		if len(seg.v) != seg.n {
			return fmt.Errorf("%s must be %d chars", seg.name, seg.n)
		}
		if strings.Trim(seg.v, alphabet) != "" {
			return fmt.Errorf("%s must be [a-z0-9]", seg.name)
		}
	}
	return nil
}

// hash36 maps s to n base36 chars. It takes the value modulo 36^n of the first
// 8 bytes of sha256, i.e. the low-order digits, which are uniform (the leading
// digits of a base36 rendering of a 256-bit number are not).
func hash36(s string, n int) string {
	sum := sha256.Sum256([]byte(s))
	v := binary.BigEndian.Uint64(sum[:8])
	mod := uint64(1)
	for range n {
		mod *= 36
	}
	out := strconv.FormatUint(v%mod, 36)
	return strings.Repeat("0", n-len(out)) + out
}

// random36 returns n uniformly random base36 chars.
func random36(n int) (string, error) {
	const limit = 252 // largest multiple of 36 <= 256: reject above it to avoid bias
	out := make([]byte, 0, n)
	buf := make([]byte, n*2)
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if b < limit {
				out = append(out, alphabet[b%36])
				if len(out) == n {
					break
				}
			}
		}
	}
	return string(out), nil
}
