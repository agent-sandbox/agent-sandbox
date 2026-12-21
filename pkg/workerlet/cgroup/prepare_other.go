//go:build !linux

package cgroup

import "errors"

func Prepare([]Mount) (int, error) { return 0, errors.New("cgroup preparation requires Linux") }

func LimitSandboxes([]Mount, int, int64, int64) error {
	return errors.New("cgroup preparation requires Linux")
}
