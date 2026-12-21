package kuberetry

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestDo(t *testing.T) {
	gr := schema.GroupResource{Resource: "leases"}
	n := 0
	err := Do(context.Background(), func(context.Context, int) error {
		n++
		if n < 3 {
			return apierrors.NewServiceUnavailable("busy")
		}
		return nil
	})
	if err != nil || n != 3 {
		t.Fatalf("transient: n=%d err=%v", n, err)
	}
	n = 0
	err = Do(context.Background(), func(context.Context, int) error { n++; return apierrors.NewNotFound(gr, "x") })
	if !apierrors.IsNotFound(err) || n != 1 {
		t.Fatalf("permanent: n=%d err=%v", n, err)
	}
	n = 0
	err = Do(context.Background(), func(context.Context, int) error { n++; return apierrors.NewInternalError(errors.New("x")) })
	if err == nil || n != 3 {
		t.Fatalf("exhausted: n=%d", n)
	}
	if Transient(apierrors.NewConflict(gr, "x", errors.New("c"))) {
		t.Fatal("conflict is not transient")
	}
}
