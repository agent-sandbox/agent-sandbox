package apiserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"sync"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/sandboxid"
)

// Principal is an authenticated caller. The raw API key is never stored.
type Principal struct {
	Name     string
	Owner    string // sha256 hex of the normalized key; recorded on sandboxes
	KeyShort string // sandbox ID prefix, for humans only
}

// NormalizeKey: see config.NormalizeKey.
func NormalizeKey(key string) string { return config.NormalizeKey(key) }

func newPrincipal(name, normalized string) Principal {
	sum := sha256.Sum256([]byte(normalized))
	return Principal{Name: name, Owner: hex.EncodeToString(sum[:]), KeyShort: sandboxid.KeySegment(name, normalized)}
}

// KeyStore holds the API keys of the ConfigMap key apiKeys.json, already
// validated (config.Parse). Set replaces them (ConfigMap watch).
type KeyStore struct {
	mu   sync.RWMutex
	keys map[string]Principal // normalized key -> principal
}

func NewKeyStore() *KeyStore { return &KeyStore{keys: map[string]Principal{}} }

// Set replaces the keys and returns how many there are.
func (ks *KeyStore) Set(list []config.APIKey) int {
	keys := make(map[string]Principal, len(list))
	for _, k := range list {
		norm := NormalizeKey(k.Key)
		keys[norm] = newPrincipal(k.Name, norm)
	}
	ks.mu.Lock()
	ks.keys = keys
	ks.mu.Unlock()
	if len(keys) == 0 {
		slog.Warn("no API keys configured: every E2B API request is rejected")
	} else {
		slog.Info("api keys loaded", "count", len(keys))
	}
	return len(keys)
}

func (ks *KeyStore) Lookup(key string) (Principal, bool) {
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	p, ok := ks.keys[NormalizeKey(key)]
	return p, ok
}

type principalKey struct{}

func principalFrom(ctx context.Context) Principal {
	p, _ := ctx.Value(principalKey{}).(Principal)
	return p
}

// requireAPIKey authenticates E2B control-plane requests (X-API-Key or ?api_key=).
func (ks *KeyStore) requireAPIKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-API-Key")
		if key == "" {
			key = r.URL.Query().Get("api_key")
		}
		p, ok := ks.Lookup(key)
		if !ok {
			writeE2BError(w, http.StatusUnauthorized, "invalid API key")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	}
}
