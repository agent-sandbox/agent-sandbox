//go:build !linux

package network

import (
	"context"
	"errors"
)

var errLinuxOnly = errors.New("sandbox network requires Linux; use network: dev")

func (s *Sandbox) Init(context.Context) error                              { return errLinuxOnly }
func (s *Sandbox) Setup(context.Context, string, Limits) (Endpoint, error) { return nil, errLinuxOnly }
