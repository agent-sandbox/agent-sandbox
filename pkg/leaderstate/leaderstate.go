// Package leaderstate keeps small pieces of state that only the leader
// produces, in the annotations of a Lease of its own (not the election Lease,
// whose client-go renewals read and write it every 2 s): the leader's action
// history, the last lifecycle scan. They survive a leader change and any
// replica can read them.
package leaderstate

import (
	"context"
	"sync"
	"time"

	coordv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Annotation keys of the state Lease.
const (
	KeyScalerActions = "agent-sandbox.github.io/scaler-actions"
	KeyLifecycleScan = "agent-sandbox.github.io/lifecycle-scan"
)

// readCacheTTL bounds how stale Get may be; the admin API is polled by UIs.
const readCacheTTL = 2 * time.Second

// maxConflictRetries bounds Update's retries on a concurrent write.
const maxConflictRetries = 5

type Store struct {
	client    kubernetes.Interface
	namespace string
	name      string

	mu       sync.Mutex
	cache    map[string]string
	cachedAt time.Time
}

// New returns a Store on the Lease namespace/name (created on the first write).
func New(client kubernetes.Interface, namespace, name string) *Store {
	return &Store{client: client, namespace: namespace, name: name}
}

// Name of the state Lease for an election Lease.
func Name(electionLease string) string { return electionLease + "-state" }

// Get returns the annotations of the state Lease (empty if it does not exist
// yet), cached for a couple of seconds. The map must not be modified.
func (s *Store) Get(ctx context.Context) (map[string]string, error) {
	s.mu.Lock()
	if s.cache != nil && time.Since(s.cachedAt) < readCacheTTL {
		c := s.cache
		s.mu.Unlock()
		return c, nil
	}
	s.mu.Unlock()
	l, err := s.client.CoordinationV1().Leases(s.namespace).Get(ctx, s.name, metav1.GetOptions{})
	ann := map[string]string{}
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return nil, err
	default:
		ann = l.Annotations
	}
	s.mu.Lock()
	s.cache, s.cachedAt = ann, time.Now()
	s.mu.Unlock()
	return ann, nil
}

// Update sets the annotation key to fn(old value), creating the Lease if
// needed. A concurrent write (a second leader during a handover) makes it
// read again and re-apply fn, so fn must merge rather than replace.
func (s *Store) Update(ctx context.Context, key string, fn func(old string) (string, error)) error {
	leases := s.client.CoordinationV1().Leases(s.namespace)
	var err error
	for i := 0; i < maxConflictRetries; i++ {
		var l *coordv1.Lease
		l, err = leases.Get(ctx, s.name, metav1.GetOptions{})
		create := apierrors.IsNotFound(err)
		if err != nil && !create {
			return err
		}
		if create {
			l = &coordv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: s.name, Namespace: s.namespace}}
		}
		val, ferr := fn(l.Annotations[key])
		if ferr != nil {
			return ferr
		}
		if l.Annotations == nil {
			l.Annotations = map[string]string{}
		}
		l.Annotations[key] = val
		if create {
			_, err = leases.Create(ctx, l, metav1.CreateOptions{})
		} else {
			_, err = leases.Update(ctx, l, metav1.UpdateOptions{}) // resourceVersion from the Get: conflict if written since
		}
		if err == nil {
			s.mu.Lock()
			s.cache = nil
			s.mu.Unlock()
			return nil
		}
		if !apierrors.IsConflict(err) && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	return err
}
