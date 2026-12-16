/*
 * Copyright 2025 The https://github.com/agent-sandbox/agent-sandbox Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package sandbox

import (
	"fmt"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	v1meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
)

// MaxTimeout is the longest sandbox timeout in seconds (one day).
const MaxTimeout = 60 * 60 * 24

// AnnotationTimeoutResetAt is when the timeout was last set (E2B set_timeout); the new timeout counts from it.
const AnnotationTimeoutResetAt = "agent-sandbox.github.io/timeout-reset-at"

// TimeoutBase returns when the current timeout window started: the latest of creation,
// the last resume and the last SetTimeout. A resume after SetTimeout restarts the window
// with the stored timeout.
func (sb *Sandbox) TimeoutBase() time.Time {
	base := sb.CreatedAt
	if sb.ReplicaSet == nil {
		return base
	}
	for _, key := range []string{AnnotationResumedAt, AnnotationTimeoutResetAt} {
		if v := sb.ReplicaSet.Annotations[key]; v != "" {
			if t, err := time.Parse(time.RFC3339, v); err == nil && t.After(base) {
				base = t
			}
		}
	}
	return base
}

// TimeoutDeadline returns when the sandbox times out; ok is false when it has no timeout.
func (sb *Sandbox) TimeoutDeadline() (deadline time.Time, ok bool) {
	if sb.Timeout <= 0 {
		return time.Time{}, false
	}
	return sb.TimeoutBase().Add(time.Duration(sb.Timeout) * time.Second), true
}

// SetTimeout makes the sandbox time out timeout seconds from now (E2B set_timeout semantics).
// The timeout is stored in sandbox-data (a user update, so the previous value moves to
// last-applied-configuration) and the window restarts via AnnotationTimeoutResetAt.
// sb.ReplicaSet and sb.Timeout are refreshed on success.
func (s *Controller) SetTimeout(sb *Sandbox, timeout int) error {
	if timeout <= 0 || timeout > MaxTimeout {
		return fmt.Errorf("invalid timeout %d, must be between 1 and %d (seconds)", timeout, MaxTimeout)
	}
	ctx := s.rootCtx
	now := time.Now().UTC().Format(time.RFC3339)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := s.kclient.AppsV1().ReplicaSets(config.Cfg.SandboxNamespace).Get(ctx, sb.Name, v1meta.GetOptions{})
		if err != nil {
			return err
		}
		if _, err := applyConfigUpdate(latest, func(cfg map[string]any) { cfg["timeout"] = timeout }); err != nil {
			return err
		}
		// Set even when the timeout value is unchanged: the window restarts from now either way.
		anns := latest.GetAnnotations()
		if anns == nil {
			anns = map[string]string{}
		}
		anns[AnnotationTimeoutResetAt] = now
		latest.SetAnnotations(anns)

		updated, err := s.kclient.AppsV1().ReplicaSets(config.Cfg.SandboxNamespace).Update(ctx, latest, v1meta.UpdateOptions{})
		if err != nil {
			return err
		}
		sb.ReplicaSet = updated
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to set timeout of sandbox %s: %w", sb.Name, err)
	}
	sb.Timeout = timeout
	klog.Infof("Set timeout of sandbox %s to %ds from %s", sb.Name, timeout, now)
	s.lifecycleUpdated(sb)
	return nil
}
