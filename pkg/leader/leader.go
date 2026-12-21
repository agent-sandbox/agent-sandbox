// Package leader wraps client-go Lease-based leader election.
package leader

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

type Elector struct {
	client    kubernetes.Interface
	namespace string
	name      string
	identity  string

	leading atomic.Bool
	elected chan struct{} // signalled (non-blocking) on every election win
	cfg     leaderelection.LeaderElectionConfig
}

// New creates an elector for the Lease namespace/name, identified by identity
// (usually the Pod name).
func New(client kubernetes.Interface, namespace, name, identity string) *Elector {
	e := &Elector{client: client, namespace: namespace, name: name, identity: identity, elected: make(chan struct{}, 1)}
	e.cfg = leaderelection.LeaderElectionConfig{
		Lock: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Namespace: namespace, Name: name},
			Client:     client.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: identity},
		},
		LeaseDuration:   15 * time.Second,
		RenewDeadline:   10 * time.Second,
		RetryPeriod:     2 * time.Second,
		ReleaseOnCancel: true,
		Name:            name,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(context.Context) {
				slog.Info("became leader", "lease", name)
				e.leading.Store(true)
				select {
				case e.elected <- struct{}{}:
				default:
				}
			},
			OnStoppedLeading: func() {
				slog.Info("stopped leading", "lease", name)
				e.leading.Store(false)
			},
		},
	}
	return e
}

// Elected receives a value each time this process becomes leader, so leader
// duties (renewing Worker Leases) can start at once instead of on the next tick.
func (e *Elector) Elected() <-chan struct{} { return e.elected }

// IsLeader reports whether this process currently holds the lease.
func (e *Elector) IsLeader() bool { return e.leading.Load() }

// Run campaigns until ctx is done, re-entering the election after losing it.
func (e *Elector) Run(ctx context.Context) {
	for ctx.Err() == nil {
		le, err := leaderelection.NewLeaderElector(e.cfg)
		if err != nil {
			slog.Error("leader election config", "err", err)
			return
		}
		le.Run(ctx)
	}
}

// Info describes the election Lease: who leads and since when.
type Info struct {
	Holder string `json:"holder"`
	// Self: this replica is the holder.
	Self bool `json:"self"`
	// Since is when the holder acquired the lease; RenewedAt its last renewal.
	Since     *time.Time `json:"since,omitempty"`
	RenewedAt *time.Time `json:"renewedAt,omitempty"`
	// Transitions counts leader changes since the Lease was created.
	Transitions int32 `json:"transitions"`
}

// Info reads the election Lease (a released or missing Lease has no holder).
func (e *Elector) Info(ctx context.Context) (*Info, error) {
	l, err := e.client.CoordinationV1().Leases(e.namespace).Get(ctx, e.name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	info := &Info{}
	if l.Spec.HolderIdentity != nil {
		info.Holder = *l.Spec.HolderIdentity
	}
	info.Self = info.Holder != "" && info.Holder == e.identity
	if t := l.Spec.AcquireTime; t != nil {
		v := t.Time
		info.Since = &v
	}
	if t := l.Spec.RenewTime; t != nil {
		v := t.Time
		info.RenewedAt = &v
	}
	if l.Spec.LeaseTransitions != nil {
		info.Transitions = *l.Spec.LeaseTransitions
	}
	return info, nil
}
