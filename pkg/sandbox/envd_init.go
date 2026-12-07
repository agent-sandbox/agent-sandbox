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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/router"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

const (
	defaultEnvdPort = "49983"

	envdRetryInterval  = 200 * time.Millisecond
	envdRequestTimeout = 2 * time.Second
	envdTimeout        = 10 * time.Second
)

// errEnvdTokenConflict means envd already holds a different access token, which
// retrying cannot fix.
var errEnvdTokenConflict = errors.New("envd already initialized with a different access token")

// envdInitRequest is the body of envd's POST /init.
type envdInitRequest struct {
	EnvVars     map[string]string `json:"envVars,omitempty"`
	AccessToken string            `json:"accessToken,omitempty"`
}

// EnvdToken is the token envd is initialized with, which the E2B API returns to SDKs as
// envdAccessToken and the platform's own envd calls (process snapshot) send.
// Sandboxes created before EnvdAccessToken existed have their envd initialized with the
// sandbox ID, so they keep using it (also after a resume).
func (sb *Sandbox) EnvdToken() string {
	if sb.EnvdAccessToken != "" {
		return sb.EnvdAccessToken
	}
	return sb.ID
}

// newEnvdAccessToken returns a random 256-bit token, hex encoded.
func newEnvdAccessToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate envd access token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// initEnvd sends envd the sandbox access token and env vars through POST /init.
//
// envd only learns both through /init: it ignores the container environment
// (only PATH is inherited by processes) and, with no token set, accepts every
// request without authentication. It runs on every new pod, i.e. after create
// and after resume. /init is idempotent for the same token, so concurrent
// callers are safe.
//
// It is mandatory: without it nothing works in the sandbox, so a failure fails create and resume.
func (s *Controller) initEnvd(sb *Sandbox) error {
	dest, err := router.AcquireDest(s.rootCtx, sb.Name, defaultEnvdPort)
	if err != nil {
		return fmt.Errorf("acquire envd address: %w", err)
	}

	token := sb.EnvdToken()
	payload, err := json.Marshal(envdInitRequest{EnvVars: sb.EnvVars, AccessToken: token})
	if err != nil {
		return err
	}

	// envd may start after the pod is Ready, so retry until it answers.
	start := time.Now()
	var lastErr error
	err = wait.PollUntilContextTimeout(context.Background(), envdRetryInterval, envdTimeout, true, func(ctx context.Context) (bool, error) {
		lastErr = postEnvdInit(dest, token, payload)
		if errors.Is(lastErr, errEnvdTokenConflict) {
			return false, lastErr
		}
		return lastErr == nil, nil
	})
	if err != nil {
		if errors.Is(err, errEnvdTokenConflict) { // returned as is by the condition
			return err
		}
		// otherwise err is only the deadline; the last attempt tells why
		return fmt.Errorf("envd not initialized within %v: %v", envdTimeout, lastErr)
	}

	// Env var values may hold secrets; log the count only.
	klog.Infof("Initialized envd of sandbox %s with %d env vars after %v", sb.Name, len(sb.EnvVars), time.Since(start))
	return nil
}

// postEnvdInit performs one POST /init attempt.
func postEnvdInit(dest *url.URL, token string, payload []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), envdRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dest.JoinPath("/init").String(), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// Older envd (e.g. 0.2.10) authenticates /init by header once a token is set,
	// newer envd by the token in the body; sending both covers repeated inits on either.
	req.Header.Set("X-Access-Token", token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices:
		return nil
	case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusUnauthorized:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("envd init %w: status %d, body %s", errEnvdTokenConflict, resp.StatusCode, body)
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("envd init returned status %d, body %s", resp.StatusCode, body)
	}
}
