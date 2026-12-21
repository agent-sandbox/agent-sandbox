package apiserver

import (
	"net/http"
	"os"
	"path"
)

// The web console (ui/): the built files (ui/dist) are served as static files
// under /ui/, as in v1. No credential is needed for the files; the console
// sends the internal token or an API key with its API calls. The console uses
// relative asset paths and hash routing, so it works under any path prefix.

// SetUIDir sets the directory of the built console; "" or a missing
// directory: /ui/ answers 404.
func (s *Server) SetUIDir(dir string) { s.uiDir = dir }

func registerUI(mux *http.ServeMux, dir string) {
	files := http.StripPrefix("/ui/", http.FileServer(noDirListing{http.Dir(dir)}))
	mux.Handle("GET /ui/", files)
	// The bare /ui: a relative Location ("ui/"), not http.Redirect, which
	// would turn it into an absolute path. The browser resolves it against the
	// URL it requested, so a prefix stripped by a reverse proxy in front
	// (e.g. /agent-sandbox/ui seen here as /ui) is kept.
	mux.HandleFunc("GET /ui", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "ui/")
		w.WriteHeader(http.StatusMovedPermanently)
	})
}

// noDirListing hides directories without an index.html (404 instead of a
// file listing).
type noDirListing struct{ fs http.FileSystem }

func (n noDirListing) Open(name string) (http.File, error) {
	f, err := n.fs.Open(name)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if st.IsDir() {
		idx, err := n.fs.Open(path.Join(name, "index.html"))
		if err != nil {
			_ = f.Close()
			return nil, os.ErrNotExist
		}
		_ = idx.Close()
	}
	return f, nil
}
