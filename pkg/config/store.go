package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

// ErrNotFound: the template or API key an edit names does not exist.
var ErrNotFound = errors.New("not found")

// InvalidError: the edit, or the ConfigMap it would produce, is invalid.
type InvalidError struct{ Err error }

func (e *InvalidError) Error() string { return e.Err.Error() }
func (e *InvalidError) Unwrap() error { return e.Err }

func invalid(format string, a ...any) error { return &InvalidError{fmt.Errorf(format, a...)} }

// editBackoff: how a write that lost a race on the ConfigMap is retried (about
// ten attempts over a second or two, enough for a burst of concurrent edits).
var editBackoff = wait.Backoff{Steps: 12, Duration: 10 * time.Millisecond, Factor: 1.5, Jitter: 0.5}

// hotKeys are the keys that apply without a restart, the ones the config API
// writes. server.json (listen address, token) is deliberately not among them.
var hotKeys = []string{RuntimeKey, TemplatesKey, WorkerScalerKey, APIKeysKey}

// Store edits the ConfigMap that WatchConfigMap watches: the ConfigMap stays
// the only source of truth, so every replica sees the edit, applies it by
// the same path as a kubectl edit, and a restart keeps it.
type Store struct {
	kube      kubernetes.Interface
	namespace string
	name      string
}

func NewStore(kube kubernetes.Interface, namespace, name string) *Store {
	return &Store{kube: kube, namespace: namespace, name: name}
}

// Edit replaces the document of key with the result of edit, which gets the
// configuration parsed from the current ConfigMap (nil when that is invalid)
// and the current document ("" when the key is absent). The whole new
// ConfigMap is validated before it is written; a concurrent write is retried.
// It returns the configuration the new ConfigMap parses to.
func (s *Store) Edit(ctx context.Context, key string, edit func(cur *APIServer, doc string) (string, error)) (*APIServer, error) {
	if !slices.Contains(hotKeys, key) {
		return nil, invalid("key %s cannot be edited through the API", key)
	}
	var out *APIServer
	err := retry.RetryOnConflict(editBackoff, func() error {
		cms := s.kube.CoreV1().ConfigMaps(s.namespace)
		cm, err := cms.Get(ctx, s.name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		cur, _ := Parse(cm.Data)
		doc, err := edit(cur, cm.Data[key])
		if err != nil {
			return err
		}
		next := maps.Clone(cm.Data)
		if next == nil {
			next = map[string]string{}
		}
		next[key] = doc
		parsed, err := Parse(next)
		if err != nil {
			return &InvalidError{err}
		}
		parsed.Namespace = s.namespace
		cm.Data = next
		if _, err := cms.Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
			return err
		}
		out = parsed
		return nil
	})
	return out, err
}

// Replace writes body as the whole document of key.
func (s *Store) Replace(ctx context.Context, key string, body []byte) (*APIServer, error) {
	doc := strings.TrimSpace(string(body))
	if doc == "" {
		return nil, invalid("empty body")
	}
	if doc == "null" {
		// Decodes without error and changes nothing, so it would silently reset
		// the key to its defaults (for apiKeys: remove every key).
		return nil, invalid("body is null: send the document, or [] / {} to empty it")
	}
	return s.Edit(ctx, key, func(*APIServer, string) (string, error) { return doc, nil })
}

// templateNameRE: what the API accepts as a template name (it is a path
// segment and a sandbox's templateID). Only writes through the API are
// checked, so a ConfigMap that already holds other names keeps loading.
var templateNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// SetTemplate adds or replaces one template, keeping the others as written.
func (s *Store) SetTemplate(ctx context.Context, name string, body []byte) (*APIServer, error) {
	if !templateNameRE.MatchString(name) {
		return nil, invalid("template name %q: want 1-63 chars of letters, digits, '.', '_' and '-', starting with a letter or digit", name)
	}
	return s.Edit(ctx, TemplatesKey, func(cur *APIServer, doc string) (string, error) {
		m, err := templateDocs(cur, doc)
		if err != nil {
			return "", err
		}
		if !json.Valid(body) {
			return "", invalid("template %s: body is not valid JSON", name)
		}
		m[name] = body
		return marshalDoc(m)
	})
}

// DeleteTemplate removes one template (the whole set must stay valid: the
// default template cannot go).
func (s *Store) DeleteTemplate(ctx context.Context, name string) (*APIServer, error) {
	return s.Edit(ctx, TemplatesKey, func(cur *APIServer, doc string) (string, error) {
		m, err := templateDocs(cur, doc)
		if err != nil {
			return "", err
		}
		if _, ok := m[name]; !ok {
			return "", fmt.Errorf("template %s: %w", name, ErrNotFound)
		}
		delete(m, name)
		return marshalDoc(m)
	})
}

// templateDocs is the template set as documents: the key as written, or the
// effective templates (the defaults) when the key is absent.
func templateDocs(cur *APIServer, doc string) (map[string]json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	if strings.TrimSpace(doc) != "" {
		if err := json.Unmarshal([]byte(doc), &m); err != nil {
			return nil, invalid("%s: %v", TemplatesKey, err)
		}
		return m, nil
	}
	if cur == nil {
		return nil, invalid("the current ConfigMap is invalid: replace %s as a whole instead", TemplatesKey)
	}
	for k, t := range cur.Templates {
		b, err := json.Marshal(t)
		if err != nil {
			return nil, err
		}
		m[k] = b
	}
	return m, nil
}

// SetAPIKey adds or replaces the API key named name.
func (s *Store) SetAPIKey(ctx context.Context, k APIKey) (*APIServer, error) {
	return s.Edit(ctx, APIKeysKey, func(cur *APIServer, _ string) (string, error) {
		if cur == nil {
			return "", invalid("the current ConfigMap is invalid: replace %s as a whole instead", APIKeysKey)
		}
		keys := slices.Clone(cur.APIKeys)
		if i := slices.IndexFunc(keys, func(o APIKey) bool { return o.Name == k.Name }); i >= 0 {
			keys[i] = k
		} else {
			keys = append(keys, k)
		}
		return marshalDoc(keys)
	})
}

// DeleteAPIKey removes the API key named name.
func (s *Store) DeleteAPIKey(ctx context.Context, name string) (*APIServer, error) {
	return s.Edit(ctx, APIKeysKey, func(cur *APIServer, _ string) (string, error) {
		if cur == nil {
			return "", invalid("the current ConfigMap is invalid: replace %s as a whole instead", APIKeysKey)
		}
		keys := slices.DeleteFunc(slices.Clone(cur.APIKeys), func(o APIKey) bool { return o.Name == name })
		if len(keys) == len(cur.APIKeys) {
			return "", fmt.Errorf("api key %s: %w", name, ErrNotFound)
		}
		if len(keys) == 0 {
			return "[]", nil
		}
		return marshalDoc(keys)
	})
}

func marshalDoc(v any) (string, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	return string(b), err
}
