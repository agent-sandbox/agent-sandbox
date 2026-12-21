package apiserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
)

// Config API: the settings that apply without a restart (runtime.json,
// templates.json, workerScaler.json, apiKeys.json), read from the running
// configuration and written to the ConfigMap, which every replica watches
// (docs/05-api.md §5.3). server.json is not exposed.

const (
	configBase     = "/api/v1/config"
	maxConfigBytes = 4 << 20
)

// SetConfigStore enables the write side of the config API.
func (s *Server) SetConfigStore(st *config.Store) { s.cfgStore = st }

func (s *Server) registerConfigAPI(mux *http.ServeMux) {
	auth := s.requireInternalToken
	mux.HandleFunc("GET "+configBase, auth(s.getConfig))
	parts := []struct {
		path string
		key  string
		view func(*config.APIServer) any
	}{
		{"runtime", config.RuntimeKey, func(c *config.APIServer) any { return c.Runtime }},
		{"templates", config.TemplatesKey, func(c *config.APIServer) any { return c.Templates }},
		{"workerscaler", config.WorkerScalerKey, func(c *config.APIServer) any { return c.WorkerScaler }},
		{"apikeys", config.APIKeysKey, func(c *config.APIServer) any { return maskKeys(c.APIKeys) }},
	}
	for _, p := range parts {
		mux.HandleFunc("GET "+configBase+"/"+p.path, auth(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, p.view(s.conf()))
		}))
		mux.HandleFunc("PUT "+configBase+"/"+p.path, auth(func(w http.ResponseWriter, r *http.Request) {
			s.writeConfig(w, r, p.view, func(st *config.Store, body []byte) (*config.APIServer, error) {
				return st.Replace(r.Context(), p.key, body)
			})
		}))
	}
	mux.HandleFunc("GET "+configBase+"/templates/{name}", auth(s.getTemplate))
	mux.HandleFunc("PUT "+configBase+"/templates/{name}", auth(func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		s.writeConfig(w, r, func(c *config.APIServer) any { return c.Templates[name] },
			func(st *config.Store, body []byte) (*config.APIServer, error) {
				return st.SetTemplate(r.Context(), name, body)
			})
	}))
	mux.HandleFunc("DELETE "+configBase+"/templates/{name}", auth(func(w http.ResponseWriter, r *http.Request) {
		s.writeConfig(w, r, func(c *config.APIServer) any { return c.Templates },
			func(st *config.Store, _ []byte) (*config.APIServer, error) {
				return st.DeleteTemplate(r.Context(), r.PathValue("name"))
			})
	}))
	mux.HandleFunc("PUT "+configBase+"/apikeys/{name}", auth(func(w http.ResponseWriter, r *http.Request) {
		s.writeConfig(w, r, func(c *config.APIServer) any { return maskKeys(c.APIKeys) },
			func(st *config.Store, body []byte) (*config.APIServer, error) {
				dec := json.NewDecoder(bytes.NewReader(body))
				dec.DisallowUnknownFields()
				var in struct {
					Key      string            `json:"key"`
					Metadata map[string]string `json:"metadata"`
				}
				if err := dec.Decode(&in); err != nil {
					return nil, &config.InvalidError{Err: err}
				}
				k := config.APIKey{Name: r.PathValue("name"), Key: in.Key, Metadata: in.Metadata}
				return st.SetAPIKey(r.Context(), k)
			})
	}))
	mux.HandleFunc("DELETE "+configBase+"/apikeys/{name}", auth(func(w http.ResponseWriter, r *http.Request) {
		s.writeConfig(w, r, func(c *config.APIServer) any { return maskKeys(c.APIKeys) },
			func(st *config.Store, _ []byte) (*config.APIServer, error) {
				return st.DeleteAPIKey(r.Context(), r.PathValue("name"))
			})
	}))
}

func (s *Server) getConfig(w http.ResponseWriter, _ *http.Request) {
	c := s.conf()
	writeJSON(w, http.StatusOK, map[string]any{
		"runtime":      c.Runtime,
		"templates":    c.Templates,
		"workerScaler": c.WorkerScaler,
		"apiKeys":      maskKeys(c.APIKeys),
	})
}

func (s *Server) getTemplate(w http.ResponseWriter, r *http.Request) {
	t, ok := s.conf().Templates[r.PathValue("name")]
	if !ok {
		writeE2BError(w, http.StatusNotFound, "template "+r.PathValue("name")+" not found")
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// writeConfig runs one edit and answers with the new view of what it touched.
// The edit is in the ConfigMap when this returns; the replicas apply it within
// moments (the ConfigMap watch), so GET may still show the old value briefly.
func (s *Server) writeConfig(w http.ResponseWriter, r *http.Request, view func(*config.APIServer) any,
	edit func(*config.Store, []byte) (*config.APIServer, error)) {
	if s.cfgStore == nil {
		writeE2BError(w, http.StatusNotImplemented, "config editing is not enabled")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxConfigBytes))
	if err != nil {
		writeE2BError(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	next, err := edit(s.cfgStore, body)
	if err != nil {
		var inv *config.InvalidError
		switch {
		case errors.As(err, &inv):
			writeE2BError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, config.ErrNotFound):
			writeE2BError(w, http.StatusNotFound, err.Error())
		case apierrors.IsConflict(err):
			writeE2BError(w, http.StatusConflict, "the ConfigMap changed concurrently; retry")
		default:
			writeE2BError(w, http.StatusInternalServerError, "write configmap: "+err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, view(next))
}

// maskedKey is an API key as the API shows it: the secret is cut.
type maskedKey struct {
	Name     string            `json:"name"`
	Key      string            `json:"key"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

func maskKeys(keys []config.APIKey) []maskedKey {
	out := make([]maskedKey, 0, len(keys))
	for _, k := range keys {
		m := "****"
		if len(k.Key) > 8 {
			m = k.Key[:4] + "****"
		}
		out = append(out, maskedKey{Name: k.Name, Key: m, Metadata: k.Metadata})
	}
	return out
}
