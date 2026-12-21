package apiserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/leader"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// Every Worker is listed; one that is not running says so without a request.
func TestAdminWorkerMetrics(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := config.DefaultAPIServer()
	cfg.Namespace = "ns"
	pod, lease := workerObjects()
	pod.Status.Phase = corev1.PodPending
	s := New(cfg, fake.NewSimpleClientset(pod, lease), nil, "tok", leader.New(fake.NewSimpleClientset(), "ns", "l", "me"))
	if err := s.reg.Start(ctx); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.registerAdminAPI(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/admin/v1/workers/metrics", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("without token: %d", rec.Code)
	}
	req := httptest.NewRequest("GET", "/admin/v1/workers/metrics", nil)
	req.Header.Set(workerapi.TokenHeader, "tok")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var body struct{ Workers []AdminWorkerMetrics }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("%d %s %v", rec.Code, rec.Body, err)
	}
	if len(body.Workers) != 1 || body.Workers[0].Worker != pod.Name || body.Workers[0].Error != "not running" || body.Workers[0].Metrics != nil {
		t.Fatalf("%+v", body.Workers)
	}
}
