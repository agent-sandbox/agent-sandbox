package apiserver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/leader"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

// A Worker of 4750m/25344MiB allocatable, 4750m/24320MiB max limit.
func workerObjects() (*corev1.Pod, *coordv1.Lease) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "w-abcdefghijkl", Namespace: "ns", UID: "uid-1", Labels: map[string]string{workerapi.LabelRole: workerapi.RoleWorker}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	st, _ := json.Marshal(workerapi.WorkerStatus{
		Allocatable: workerapi.Resources{CPUMilli: 4750, MemoryMiB: 25344, Sandboxes: 1000},
		MaxLimit:    workerapi.Resources{CPUMilli: 4750, MemoryMiB: 24320},
	})
	now := metav1.NewMicroTime(time.Now())
	lease := &coordv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "w-abcdefghijkl", Namespace: "ns", Labels: map[string]string{workerapi.LabelRole: workerapi.RoleWorker},
			Annotations: map[string]string{workerapi.AnnotationWorkerStatus: string(st)}},
		Spec: coordv1.LeaseSpec{RenewTime: &now},
	}
	return pod, lease
}

func TestNeverFits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := config.DefaultAPIServer()
	cfg.Namespace = "ns"

	// No Worker known yet: wait (the pool's first Worker is coming).
	empty := New(cfg, fake.NewSimpleClientset(), nil, "t", leader.New(fake.NewSimpleClientset(), "ns", "l", "me"))
	if err := empty.reg.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if empty.neverFits(workerapi.SandboxResources{CPURequestMilli: 100, CPULimitMilli: 1000, MemoryRequestMiB: 512, MemoryLimitMiB: 1024}) {
		t.Fatal("no Worker yet should mean wait, not fail")
	}

	pod, lease := workerObjects()
	s := New(cfg, fake.NewSimpleClientset(pod, lease), nil, "t", leader.New(fake.NewSimpleClientset(), "ns", "l", "me"))
	if err := s.reg.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		r    workerapi.SandboxResources
		want bool
	}{
		"base fits an empty Worker": {workerapi.SandboxResources{CPURequestMilli: 100, CPULimitMilli: 1000, MemoryRequestMiB: 512, MemoryLimitMiB: 1024}, false},
		"request above allocatable": {workerapi.SandboxResources{CPURequestMilli: 6000, CPULimitMilli: 6000, MemoryRequestMiB: 512, MemoryLimitMiB: 1024}, true},
		"limit above maxLimit":      {workerapi.SandboxResources{CPURequestMilli: 100, CPULimitMilli: 8000, MemoryRequestMiB: 512, MemoryLimitMiB: 1024}, true},
	} {
		if got := s.neverFits(tc.r); got != tc.want {
			t.Errorf("%s: neverFits = %v, want %v", name, got, tc.want)
		}
	}
}
