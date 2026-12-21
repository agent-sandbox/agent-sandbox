package workerscaler

import (
	"context"
	"log/slog"
	"slices"
	"sort"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/apiserver/registry"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/safe"
)

// templateImages lists the distinct images of all templates, sorted.
func templateImages(cfg *config.APIServer) []string {
	var out []string
	for _, t := range cfg.Templates {
		if !slices.Contains(out, t.Image) {
			out = append(out, t.Image)
		}
	}
	sort.Strings(out)
	return out
}

// pushImages hands a Worker the full list of template images to keep
// cached (PUT /internal/v1/images): it pulls what it lacks in the
// background, one at a time (docs/03-workerlet.md §6.1). Sent without checking what the Worker
// has; sending the same list again is harmless.
func (s *Scaler) pushImages(w *registry.Worker, images []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := s.client.SetImages(ctx, w.Endpoint(), images)
	if err != nil {
		slog.Warn("push image list to worker failed", "worker", w.Name, "err", err)
		return
	}
	pending := 0
	for _, d := range st.Desired {
		if d.State != "cached" {
			pending++
		}
	}
	slog.Info("image list pushed to worker", "worker", w.Name, "images", len(images), "notCachedYet", pending)
}

// syncImages (leader, every pass) sends the list to every Ready Worker when
// it differs from the one last sent: templates changed, or this replica
// just became leader (it does not know what the previous one sent).
func (s *Scaler) syncImages(ws []*registry.Worker) {
	images := templateImages(s.src.Config())
	s.mu.Lock()
	same := s.imagesSent != nil && slices.Equal(s.imagesSent, images)
	s.imagesSent = images
	s.mu.Unlock()
	if same {
		return
	}
	slog.Info("pushing the template image list to the workers", "images", images)
	for _, w := range ws {
		if w.Ready && w.Routable() {
			safe.Go("pushImages "+w.Name, func() { s.pushImages(w, images) })
		}
	}
}
