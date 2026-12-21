package runtime

import (
	"context"
	"sync"
)

// Fake starts nothing. It lets the control plane (ApiServer, scheduling,
// Lease, routing) be developed and tested without gVisor, e.g. on macOS.
type Fake struct{}

func (Fake) Start(context.Context, Spec) (Instance, error) {
	return &fakeInstance{done: make(chan struct{})}, nil
}

func (Fake) Cleanup(context.Context) error { return nil }

type fakeInstance struct {
	once sync.Once
	done chan struct{}
}

func (f *fakeInstance) Done() <-chan struct{} { return f.done }

func (f *fakeInstance) Destroy(context.Context) error {
	f.once.Do(func() { close(f.done) })
	return nil
}
