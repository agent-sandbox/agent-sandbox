package leaderstate

import (
	"context"
	"testing"

	coordv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestUpdateCreatesThenMerges(t *testing.T) {
	s := New(fake.NewSimpleClientset(), "ns", Name("elect"))
	ctx := context.Background()
	if s.name != "elect-state" {
		t.Fatal(s.name)
	}
	if ann, err := s.Get(ctx); err != nil || len(ann) != 0 {
		t.Fatalf("empty: %v %v", ann, err)
	}
	set := func(v string) error {
		return s.Update(ctx, KeyScalerActions, func(old string) (string, error) { return old + v, nil })
	}
	if err := set("a"); err != nil {
		t.Fatal(err)
	}
	if err := set("b"); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(ctx, KeyLifecycleScan, func(string) (string, error) { return "x", nil }); err != nil {
		t.Fatal(err)
	}
	ann, _ := s.Get(ctx)
	if ann[KeyScalerActions] != "ab" || ann[KeyLifecycleScan] != "x" {
		t.Fatalf("%v", ann)
	}
}

// A conflicting write (another replica) makes Update read again and re-apply.
func TestUpdateRetriesOnConflict(t *testing.T) {
	kube := fake.NewSimpleClientset(&coordv1.Lease{})
	s := New(kube, "ns", "st")
	ctx := context.Background()
	_ = s.Update(ctx, "k", func(string) (string, error) { return "1", nil })
	conflicts := 1
	kube.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if conflicts > 0 {
			conflicts--
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "leases"}, "st", nil)
		}
		return false, nil, nil
	})
	calls := 0
	err := s.Update(ctx, "k", func(old string) (string, error) { calls++; return old + "2", nil })
	if err != nil || calls != 2 {
		t.Fatalf("err %v calls %d", err, calls)
	}
	if ann, _ := s.Get(ctx); ann["k"] != "12" {
		t.Fatalf("%v", ann)
	}
}
