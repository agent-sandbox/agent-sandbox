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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agent-sandbox/agent-sandbox/pkg/activator"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/telemetry"
	"github.com/agent-sandbox/agent-sandbox/pkg/utils"
	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	v1core "k8s.io/api/core/v1"
	v1meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metrics "k8s.io/metrics/pkg/client/clientset/versioned"
	kubeclient "knative.dev/pkg/client/injection/kube/client"
	rsclient "knative.dev/pkg/client/injection/kube/informers/apps/v1/replicaset"
	podclient "knative.dev/pkg/client/injection/kube/informers/core/v1/pod"
)

type Controller struct {
	kclient       kubernetes.Interface
	MetricsClient *metrics.Clientset
	kcfg          *rest.Config
	rootCtx       context.Context
	pl            *PoolManager
	recorder      record.EventRecorder
}

func NewController(ctx context.Context, cfg *rest.Config, pl *PoolManager, recorder record.EventRecorder) *Controller {
	c := kubeclient.Get(ctx)
	sh := &Controller{
		rootCtx:  ctx,
		kclient:  c,
		kcfg:     cfg,
		pl:       pl,
		recorder: recorder,
	}
	return sh
}

// ErrSandboxNotFound is matched (errors.Is) by lookups that found no sandbox, and by
// GetOwned/GetOwnedByID when the caller may not access it.
var ErrSandboxNotFound = errors.New("sandbox not found")

// notFoundError keeps the existing per-lookup messages while matching ErrSandboxNotFound.
type notFoundError struct{ msg string }

func (e *notFoundError) Error() string        { return e.msg }
func (e *notFoundError) Is(target error) bool { return target == ErrSandboxNotFound }

// GetOwned returns sandbox `name` if caller may access it (Sandbox.AccessibleBy). A sandbox the
// caller may not access yields ErrSandboxNotFound, so other tenants' sandboxes are not revealed.
// This is the single access check for name-based APIs (REST, MCP).
func (s *Controller) GetOwned(name, caller string) (*Sandbox, error) {
	sb, err := s.Get(name)
	if err != nil {
		return nil, err
	}
	if !sb.AccessibleBy(caller) {
		return nil, &notFoundError{msg: fmt.Sprintf("no Sandbox found with name %s", name)}
	}
	return sb, nil
}

// GetOwnedByID is GetOwned for ID-based APIs (E2B).
func (s *Controller) GetOwnedByID(id, caller string) (*Sandbox, error) {
	sb, err := s.GetByID(id)
	if err != nil {
		return nil, err
	}
	if !sb.AccessibleBy(caller) {
		return nil, &notFoundError{msg: fmt.Sprintf("no rs found with id %s", id)}
	}
	return sb, nil
}

func (s *Controller) GetRSByID(id string) (*v1.ReplicaSet, error) {
	selector := labels.Set{IDLabel: id, PoolLabel: "false"}.AsSelector()
	rss, err := rsclient.Get(s.rootCtx).Lister().ReplicaSets(config.Cfg.SandboxNamespace).List(selector)
	if err != nil {
		klog.Errorf("Failed to list rs, id %s error %v", id, err)
		return nil, err
	}
	if len(rss) == 0 {
		klog.Warningf("No rs found with id %s", id)
		return nil, &notFoundError{msg: fmt.Sprintf("no rs found with id %s", id)}
	}
	return rss[0], nil
}

func (s *Controller) GetByID(id string) (*Sandbox, error) {
	rs, err := s.GetRSByID(id)
	if err != nil {
		return nil, err
	}
	return s.GetSandbox(rs)
}

func (s *Controller) Get(name string) (*Sandbox, error) {
	selector, _ := labels.Parse(fmt.Sprintf("sandbox=%s", name))
	rss, err := rsclient.Get(s.rootCtx).Lister().ReplicaSets(config.Cfg.SandboxNamespace).List(selector)
	if err != nil {
		return nil, err
	}

	if len(rss) == 0 {
		return nil, &notFoundError{msg: fmt.Sprintf("no Sandbox found with name %s", name)}
	}

	return s.GetSandbox(rss[0])
}

func (s *Controller) GetSandbox(rs *v1.ReplicaSet) (*Sandbox, error) {
	raw := rs.Annotations[AnnotationSandboxData]
	sb := &Sandbox{}
	json.Unmarshal([]byte(raw), sb)
	sb.ReplicaSet = rs.DeepCopy()
	sb.Status = deriveSandboxStatus(rs)
	sb.RefreshRuntimeMetadata()

	return sb, nil
}

func deriveSandboxStatus(rs *v1.ReplicaSet) SandboxState {
	replicas := int32(0)
	if rs.Spec.Replicas != nil {
		replicas = *rs.Spec.Replicas
	}
	if rs.Annotations[AnnotationPaused] == "true" {
		return Paused
	}
	if replicas > 0 && replicas == rs.Status.ReadyReplicas {
		return Running
	}
	return Creating
}

func (s *Controller) ListPoolByNames(names []string) ([]*Sandbox, error) {
	selectorString := fmt.Sprintf("%s=true,%s in (%s)", PoolLabel, TPLLabel, strings.Join(names, ","))
	selector, _ := labels.Parse(selectorString)

	return s.DoList(selector)
}

func (s *Controller) ListAllPool() ([]*Sandbox, error) {
	selector := labels.Set{
		"owner":   "agent-sandbox",
		PoolLabel: "true",
	}.AsSelector()

	return s.DoList(selector)
}

func (s *Controller) ListPoolSandbox(name string) ([]*Sandbox, error) {
	selector := labels.Set{
		"owner":   "agent-sandbox",
		PoolLabel: "true",
		TPLLabel:  name,
	}.AsSelector()

	return s.DoList(selector)
}

func (s *Controller) ListAll() ([]*Sandbox, error) {
	selector := labels.Set{
		"owner":   "agent-sandbox",
		PoolLabel: "false",
	}.AsSelector()

	return s.DoList(selector)
}

// List returns the user's sandboxes matching labelSelector (K8s selector syntax over user labels, "" = all).
// Filtering runs on the ReplicaSet lister; an invalid selector returns ErrInvalidLabelSelector.
func (s *Controller) List(user, labelSelector string) ([]*Sandbox, error) {
	selector, err := BuildListSelector(user, labelSelector)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidLabelSelector, err)
	}
	return s.DoList(selector)
}

func (s *Controller) DoList(selector labels.Selector) ([]*Sandbox, error) {
	rss, err := rsclient.Get(s.rootCtx).Lister().List(selector)
	if err != nil {
		klog.Errorf("failed to list sandboxes: %v", err)
		return nil, err
	}
	var sandboxes = []*Sandbox{}
	for _, rs := range rss {
		raw := rs.Annotations[AnnotationSandboxData]
		sb := &Sandbox{}
		json.Unmarshal([]byte(raw), sb)
		sb.ReplicaSet = rs.DeepCopy()
		sb.Status = deriveSandboxStatus(rs)

		sandboxes = append(sandboxes, sb)
	}
	//sort by CreatedAt desc
	sort.Slice(sandboxes, func(i, j int) bool {
		return sandboxes[i].CreatedAt.After(sandboxes[j].CreatedAt)
	})
	return sandboxes, nil
}

func IsAcquireError(err error) bool {
	return err != nil
}

var CreateRetry = wait.Backoff{
	Steps:    3,
	Duration: 50 * time.Millisecond,
	Factor:   1.0,
	Jitter:   1.0,
}

// Create creates the sandbox and waits until it is ready, including envd init.
func (s *Controller) Create(sb *Sandbox) (*Sandbox, error) {
	var err error

	start := time.Now()
	defer func() {
		tlog := telemetry.TLog{EventName: telemetry.EventNameSandboxCreate, Message: sb.String()}
		tlog.Success = true
		if err != nil {
			tlog.Success = false
			tlog.Message = fmt.Sprintf("sandbox: %s, error: %v", sb.String(), err)
		}
		tlog.Duration = time.Since(start).Seconds()
		TLog(sb, tlog)
	}()

	// retry to AcquirePoolReplicaSet if error is conflict,
	//because multiple sandboxes may try to acquire the same pool replicaset
	acquired := &v1.ReplicaSet{}
	fromPool := false

	if sb.TemplateObj.Pool.Size > 0 {
		err = retry.OnError(CreateRetry, IsAcquireError, func() error {
			a, p, e := s.pl.AcquirePoolReplicaSet(sb)
			acquired = a
			fromPool = p
			return e
		})
	} else {
		acquired, err = s.pl.createSingleReplicaSet(sb)
	}

	if err != nil {
		errMsg := fmt.Errorf("failed to create sandbox, error=%v, sandbox=%v", err, sb)
		klog.Error(errMsg)
		return nil, errMsg
	}

	sb.ReplicaSet = acquired

	// Wait for ReplicaSet to be ready
	if fromPool && sb.TemplateObj.Pool.StartupCmd != "" {
		err = s.StartupPoolReplicaSet(sb, false)
	} else {
		err = s.WaitForReplicaSetReady(sb)
	}

	if err != nil {
		// Attach pod status and RS/Pod events so callers see the root cause (e.g. Unschedulable, ImagePullBackOff).
		errMsg := fmt.Errorf("timeout waiting for sandbox %s ready! error: %v", sb.Name, err)
		if diag := s.DiagnoseSandbox(sb.Name); diag != "" {
			errMsg = fmt.Errorf("%w; diagnostics: %s", errMsg, diag)
		}
		klog.Error(errMsg)
		return sb, errMsg
	}

	// mandatory; on failure the ReplicaSet is kept for troubleshooting
	if err = s.initEnvd(sb); err != nil {
		err = fmt.Errorf("envd init: %w", err)
		klog.Errorf("Failed to create sandbox %s: %v", sb.Name, err)
		return sb, err
	}

	sb.Status = Running
	s.lifecycleCreated(sb)
	return sb, nil
}

func (s *Controller) GetInstances(name string) []*v1core.Pod {
	selector, _ := labels.Parse(fmt.Sprintf("sandbox=%s", name))
	pods, err := podclient.Get(s.rootCtx).Lister().Pods(config.Cfg.SandboxNamespace).List(selector)
	if err != nil {
		klog.Errorf("failed to list pods, %v", err)
		return []*v1core.Pod{}
	}
	return pods
}

func (s *Controller) DeleteByIDWithReason(id, reason string) error {
	selector, _ := labels.Parse(fmt.Sprintf("sbx-id=%s", id))
	return s.doDeleteWithReason(selector, reason)
}

// DeleteWithReason deletes a sandbox by name and emits a sandbox.delete event.
// The event is emitted regardless of whether the underlying K8s delete succeeded.
func (s *Controller) DeleteWithReason(name, reason string) error {
	selector, _ := labels.Parse(fmt.Sprintf("sandbox=%s", name))
	return s.doDeleteWithReason(selector, reason)
}

func (s *Controller) DeleteByTemplateName(name string) error {
	selector := labels.Set{
		PoolLabel: "true",
		TPLLabel:  name,
	}.AsSelector()
	return s.doDeleteWithReason(selector, telemetry.ReasonTemplateCleanup)
}

func (s *Controller) doDeleteWithReason(selector labels.Selector, reason string) error {
	rss, err := rsclient.Get(s.rootCtx).Lister().ReplicaSets(config.Cfg.SandboxNamespace).List(selector)
	if err != nil {
		return err
	}
	for _, rs := range rss {
		sbx, gerr := s.GetSandbox(rs)
		if gerr != nil {
			klog.Errorf("failed to get sandbox for replicaset %s: %v", rs.Name, gerr)
		}
		err = s.kclient.AppsV1().ReplicaSets(config.Cfg.SandboxNamespace).Delete(context.TODO(), rs.Name, v1meta.DeleteOptions{})
		s.eventDelete(sbx, rs.Name, reason, err)
		s.tlogDelete(sbx, reason, err)
		if err != nil {
			klog.Errorf("failed to delete replicaset %s: %v", rs.Name, err)
		}
	}

	return err
}

func (s *Controller) tlogDelete(sbx *Sandbox, reason string, err error) {
	if sbx == nil {
		return
	}

	tlog := telemetry.TLog{
		EventName: telemetry.EventNameSandboxDelete,
		Reason:    reason,
		Success:   err == nil,
		Message:   "sandbox.delete " + reason,
	}

	// For deletes, Duration carries the sandbox's lifetime in seconds.
	if sbx != nil && !sbx.CreatedAt.IsZero() {
		tlog.Duration = time.Since(sbx.CreatedAt).Seconds()
	}
	if err != nil {
		tlog.Message = err.Error()
	}
	TLog(sbx, tlog)
}

// eventDelete records the delete outcome; a successful delete of a user sandbox is recorded as
// its lifecycle killed event (sbx may be nil when its data could not be read).
func (s *Controller) eventDelete(sbx *Sandbox, name string, reason string, err error) {
	if err == nil && sbx != nil && sbx.ID != "" && !sbx.IsPool {
		s.lifecycleKilled(sbx, reason)
		return
	}
	t := corev1.EventTypeNormal
	r := "SandboxDelete"
	m := fmt.Sprintf("Sandbox delete, name %s, reason %s", name, reason)

	if err != nil {
		t = corev1.EventTypeWarning
		r = "SandboxDeleteFailed"
		m = fmt.Sprintf("Failed to delete sandbox, name %s, error %v", name, err.Error())
	}

	activator.RecordEvent(s.recorder, t, name, r, m)
}

type SandboxLogsResult struct {
	Sandbox   string    `json:"sandbox"`
	Pod       string    `json:"pod"`
	Container string    `json:"container"`
	Logs      string    `json:"logs"`
	FetchedAt time.Time `json:"fetchedAt"`
}

type SandboxEventInvolvedObject struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Namespace  string `json:"namespace"`
	APIVersion string `json:"apiVersion"`
	FieldPath  string `json:"fieldPath"`
}

type SandboxEventItem struct {
	Name           string                     `json:"name"`
	Reason         string                     `json:"reason"`
	Type           string                     `json:"type"`
	Message        string                     `json:"message"`
	Count          int32                      `json:"count"`
	EventTime      time.Time                  `json:"eventTime"`
	FirstTimestamp time.Time                  `json:"firstTimestamp"`
	LastTimestamp  time.Time                  `json:"lastTimestamp"`
	InvolvedObject SandboxEventInvolvedObject `json:"involvedObject"`
}

type SandboxEventsResult struct {
	Items     []SandboxEventItem `json:"items"`
	FetchedAt time.Time          `json:"fetchedAt"`
}

type SandboxTerminalResult struct {
	Sandbox     string    `json:"sandbox"`
	Pod         string    `json:"pod"`
	Container   string    `json:"container"`
	Command     string    `json:"command"`
	Output      string    `json:"output"`
	ErrorOutput string    `json:"errorOutput"`
	ExecutedAt  time.Time `json:"executedAt"`
}

type SandboxTerminalSession struct {
	Sandbox   string `json:"sandbox"`
	Pod       string `json:"pod"`
	Container string `json:"container"`
}

type SandboxFileEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
	Size  int64  `json:"size"`
}

type SandboxFilesListResult struct {
	Sandbox   string             `json:"sandbox"`
	Pod       string             `json:"pod"`
	Container string             `json:"container"`
	Path      string             `json:"path"`
	Entries   []SandboxFileEntry `json:"entries"`
	FetchedAt time.Time          `json:"fetchedAt"`
}

type SandboxFileUploadResult struct {
	Sandbox    string    `json:"sandbox"`
	Pod        string    `json:"pod"`
	Container  string    `json:"container"`
	Path       string    `json:"path"`
	FileName   string    `json:"fileName"`
	UploadedAt time.Time `json:"uploadedAt"`
}

type SandboxFileDeleteResult struct {
	Sandbox   string    `json:"sandbox"`
	Pod       string    `json:"pod"`
	Container string    `json:"container"`
	Path      string    `json:"path"`
	DeletedAt time.Time `json:"deletedAt"`
}

func normalizeSandboxPath(input string) string {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "/"
	}
	if !strings.HasPrefix(trimmed, "/") {
		trimmed = "/" + trimmed
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." {
		return "/"
	}
	return cleaned
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func parseSandboxFileEntries(output string) []SandboxFileEntry {
	if strings.TrimSpace(output) == "" {
		return []SandboxFileEntry{}
	}

	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	entries := make([]SandboxFileEntry, 0, len(lines))
	for _, line := range lines {
		parts := strings.SplitN(line, "\t", 4)
		if len(parts) != 4 {
			continue
		}

		size, err := strconv.ParseInt(parts[3], 10, 64)
		if err != nil {
			size = 0
		}

		entries = append(entries, SandboxFileEntry{
			Name:  parts[0],
			Path:  parts[1],
			IsDir: parts[2] == "1",
			Size:  size,
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})

	return entries
}

func (s *Controller) ListSandboxFiles(name, filePath string) (*SandboxFilesListResult, error) {
	selected, err := s.selectSandboxPod(name)
	if err != nil {
		return nil, err
	}

	const containerName = "sandbox"
	targetPath := normalizeSandboxPath(filePath)

	cmd := []string{"sh", "-lc", fmt.Sprintf("target=%s; if [ ! -d \"$target\" ]; then echo \"path is not a directory: $target\" >&2; exit 1; fi; for entry in \"$target\"/* \"$target\"/.*; do [ -e \"$entry\" ] || continue; base=$(basename \"$entry\"); [ \"$base\" = \".\" ] || [ \"$base\" = \"..\" ] || { if [ -d \"$entry\" ]; then isDir=1; size=0; else isDir=0; size=$(wc -c < \"$entry\" | tr -d ' '); fi; printf '%%s\t%%s\t%%s\t%%s\\n' \"$base\" \"$entry\" \"$isDir\" \"$size\"; }; done", shellQuote(targetPath))}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err = utils.ExecStreamCommand(context.Background(), s.kclient, s.kcfg, config.Cfg.SandboxNamespace, selected.Name, containerName, cmd, nil, &stdout, &stderr)
	if err != nil {
		if stderr.Len() > 0 {
			return nil, fmt.Errorf("%s", strings.TrimSpace(stderr.String()))
		}
		return nil, fmt.Errorf("failed to list files in pod %s: %w", selected.Name, err)
	}

	return &SandboxFilesListResult{
		Sandbox:   name,
		Pod:       selected.Name,
		Container: containerName,
		Path:      targetPath,
		Entries:   parseSandboxFileEntries(stdout.String()),
		FetchedAt: time.Now().UTC(),
	}, nil
}

func (s *Controller) UploadSandboxFile(name, targetPath string, reader io.Reader, filename string) (*SandboxFileUploadResult, error) {
	selected, err := s.selectSandboxPod(name)
	if err != nil {
		return nil, err
	}

	const containerName = "sandbox"
	normalizedPath := normalizeSandboxPath(targetPath)
	baseName := path.Base(strings.TrimSpace(filename))
	if baseName == "" || baseName == "." || baseName == "/" {
		return nil, fmt.Errorf("invalid filename")
	}

	cmd := []string{"sh", "-lc", fmt.Sprintf("target=%s; file=%s; if [ ! -d \"$target\" ]; then echo \"path is not a directory: $target\" >&2; exit 1; fi; cat > \"$target/$file\"", shellQuote(normalizedPath), shellQuote(baseName))}

	var stderr bytes.Buffer
	err = utils.ExecStreamCommand(context.Background(), s.kclient, s.kcfg, config.Cfg.SandboxNamespace, selected.Name, containerName, cmd, reader, nil, &stderr)
	if err != nil {
		if stderr.Len() > 0 {
			return nil, fmt.Errorf("%s", strings.TrimSpace(stderr.String()))
		}
		return nil, fmt.Errorf("failed to upload file to pod %s: %w", selected.Name, err)
	}

	return &SandboxFileUploadResult{
		Sandbox:    name,
		Pod:        selected.Name,
		Container:  containerName,
		Path:       normalizedPath,
		FileName:   baseName,
		UploadedAt: time.Now().UTC(),
	}, nil
}

func (s *Controller) DownloadSandboxFile(name, filePath string, writer io.Writer) error {
	selected, err := s.selectSandboxPod(name)
	if err != nil {
		return err
	}

	const containerName = "sandbox"
	normalizedPath := normalizeSandboxPath(filePath)
	if normalizedPath == "/" {
		return fmt.Errorf("path is required")
	}

	precheckCmd := []string{"sh", "-lc", fmt.Sprintf("target=%s; if [ ! -f \"$target\" ]; then echo \"file not found: $target\" >&2; exit 1; fi", shellQuote(normalizedPath))}
	_, precheckErrOutput, precheckErr := utils.ExecCommand(s.kclient, s.kcfg, config.Cfg.SandboxNamespace, selected.Name, containerName, precheckCmd)
	if precheckErr != nil {
		if strings.TrimSpace(precheckErrOutput) != "" {
			return fmt.Errorf("%s", strings.TrimSpace(precheckErrOutput))
		}
		return fmt.Errorf("failed to validate file in pod %s: %w", selected.Name, precheckErr)
	}

	streamCmd := []string{"sh", "-lc", fmt.Sprintf("target=%s; cat \"$target\"", shellQuote(normalizedPath))}
	var stderr bytes.Buffer
	err = utils.ExecStreamCommand(context.Background(), s.kclient, s.kcfg, config.Cfg.SandboxNamespace, selected.Name, containerName, streamCmd, nil, writer, &stderr)
	if err != nil {
		if stderr.Len() > 0 {
			return fmt.Errorf("download stream failed: %s", strings.TrimSpace(stderr.String()))
		}
		return fmt.Errorf("download stream failed for pod %s: %w", selected.Name, err)
	}

	return nil
}

func (s *Controller) DeleteSandboxFile(name, filePath string) (*SandboxFileDeleteResult, error) {
	selected, err := s.selectSandboxPod(name)
	if err != nil {
		return nil, err
	}

	const containerName = "sandbox"
	normalizedPath := normalizeSandboxPath(filePath)
	if normalizedPath == "/" {
		return nil, fmt.Errorf("path is required")
	}

	cmd := []string{"sh", "-lc", fmt.Sprintf("target=%s; if [ ! -f \"$target\" ]; then echo \"file not found or not a regular file: $target\" >&2; exit 1; fi; rm -f -- \"$target\"", shellQuote(normalizedPath))}
	_, stderr, execErr := utils.ExecCommand(s.kclient, s.kcfg, config.Cfg.SandboxNamespace, selected.Name, containerName, cmd)
	if execErr != nil {
		if strings.TrimSpace(stderr) != "" {
			return nil, fmt.Errorf("%s", strings.TrimSpace(stderr))
		}
		return nil, fmt.Errorf("failed to delete path in pod %s: %w", selected.Name, execErr)
	}

	return &SandboxFileDeleteResult{
		Sandbox:   name,
		Pod:       selected.Name,
		Container: containerName,
		Path:      normalizedPath,
		DeletedAt: time.Now().UTC(),
	}, nil
}

func (s *Controller) selectSandboxPod(name string) (*v1core.Pod, error) {
	pods := s.GetInstances(name)
	if len(pods) == 0 {
		return nil, fmt.Errorf("sandbox %s has no pods", name)
	}

	selected := pods[0]
	for _, pod := range pods {
		if pod.Status.Phase == v1core.PodRunning {
			selected = pod
			break
		}
	}

	return selected, nil
}

func (s *Controller) StreamSandboxTerminal(ctx context.Context, name string, command []string, stdin io.Reader, stdout io.Writer, resizeCh <-chan utils.TerminalSize, onReady func(*SandboxTerminalSession)) error {
	if len(command) == 0 {
		return fmt.Errorf("command is required")
	}

	selected, err := s.selectSandboxPod(name)
	if err != nil {
		return err
	}

	const containerName = "sandbox"
	session := &SandboxTerminalSession{
		Sandbox:   name,
		Pod:       selected.Name,
		Container: containerName,
	}
	if onReady != nil {
		onReady(session)
	}

	if err := utils.ExecInteractiveCommand(ctx, s.kclient, s.kcfg, config.Cfg.SandboxNamespace, selected.Name, containerName, command, stdin, stdout, nil, utils.NewTerminalSizeQueue(resizeCh)); err != nil {
		return fmt.Errorf("failed to stream terminal in pod %s: %w", selected.Name, err)
	}

	return nil
}

func sandboxEventSortTime(item v1core.Event) time.Time {
	if !item.EventTime.Time.IsZero() {
		return item.EventTime.Time
	}
	if !item.LastTimestamp.Time.IsZero() {
		return item.LastTimestamp.Time
	}
	if !item.FirstTimestamp.Time.IsZero() {
		return item.FirstTimestamp.Time
	}
	if !item.CreationTimestamp.Time.IsZero() {
		return item.CreationTimestamp.Time
	}
	return time.Time{}
}

func (s *Controller) ListReplicaSetEvents(name string, limit int64) (*SandboxEventsResult, error) {
	fieldSelector := "involvedObject.kind=ReplicaSet"
	trimmedName := strings.TrimSpace(name)
	if trimmedName != "" {
		fieldSelector = fmt.Sprintf("%s,involvedObject.name=%s", fieldSelector, trimmedName)
	}

	items, err := s.kclient.CoreV1().Events(config.Cfg.SandboxNamespace).List(context.TODO(), v1meta.ListOptions{
		FieldSelector: fieldSelector,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list events: %w", err)
	}

	sort.Slice(items.Items, func(i, j int) bool {
		left := sandboxEventSortTime(items.Items[i])
		right := sandboxEventSortTime(items.Items[j])
		if left.Equal(right) {
			return items.Items[i].Name > items.Items[j].Name
		}
		return left.After(right)
	})

	results := make([]SandboxEventItem, 0, len(items.Items))
	for _, item := range items.Items {
		results = append(results, SandboxEventItem{
			Name:           item.Name,
			Reason:         item.Reason,
			Type:           item.Type,
			Message:        item.Message,
			Count:          item.Count,
			EventTime:      item.EventTime.Time.UTC(),
			FirstTimestamp: item.FirstTimestamp.Time.UTC(),
			LastTimestamp:  item.LastTimestamp.Time.UTC(),
			InvolvedObject: SandboxEventInvolvedObject{
				Kind:       item.InvolvedObject.Kind,
				Name:       item.InvolvedObject.Name,
				Namespace:  item.InvolvedObject.Namespace,
				APIVersion: item.InvolvedObject.APIVersion,
				FieldPath:  item.InvolvedObject.FieldPath,
			},
		})
		if int64(len(results)) >= limit {
			break
		}
	}

	return &SandboxEventsResult{
		Items:     results,
		FetchedAt: time.Now().UTC(),
	}, nil
}

func (s *Controller) GetSandboxLogs(name string, tailLines int64) (*SandboxLogsResult, error) {
	podName, logBytes, err := s.ReadSandboxLogs(name, v1core.PodLogOptions{TailLines: &tailLines})
	if err != nil {
		return nil, err
	}

	return &SandboxLogsResult{
		Sandbox:   name,
		Pod:       podName,
		Container: sandboxContainerName,
		Logs:      string(logBytes),
		FetchedAt: time.Now().UTC(),
	}, nil
}

// sandboxContainerName is the container in the sandbox pod that runs the user's workload.
const sandboxContainerName = "sandbox"

// ErrSandboxNoPods is matched (errors.Is) when the sandbox has no pod to read from, e.g. paused.
var ErrSandboxNoPods = errors.New("sandbox has no pods")

// ReadSandboxLogs reads the logs of the sandbox container with opts (Container is set here),
// preferring a running pod. It returns the pod read from.
func (s *Controller) ReadSandboxLogs(name string, opts v1core.PodLogOptions) (string, []byte, error) {
	pods := s.GetInstances(name)
	if len(pods) == 0 {
		return "", nil, fmt.Errorf("%w: %s", ErrSandboxNoPods, name)
	}

	selected := pods[0]
	for _, pod := range pods {
		if pod.Status.Phase == v1core.PodRunning {
			selected = pod
			break
		}
	}

	opts.Container = sandboxContainerName
	stream, err := s.kclient.CoreV1().Pods(config.Cfg.SandboxNamespace).GetLogs(selected.Name, &opts).Stream(context.TODO())
	if err != nil {
		return "", nil, fmt.Errorf("failed to stream logs for pod %s: %w", selected.Name, err)
	}
	defer stream.Close()

	logBytes, err := io.ReadAll(stream)
	if err != nil {
		return "", nil, fmt.Errorf("failed to read logs for pod %s: %w", selected.Name, err)
	}
	return selected.Name, logBytes, nil
}

func (s *Controller) ExecuteSandboxTerminal(name string, command []string) (*SandboxTerminalResult, error) {
	if len(command) == 0 {
		return nil, fmt.Errorf("command is required")
	}

	selected, err := s.selectSandboxPod(name)
	if err != nil {
		return nil, err
	}

	const containerName = "sandbox"
	output, errorOutput, err := s.ExecCommandInPod(selected.Name, command)
	if err != nil {
		return nil, fmt.Errorf("failed to execute command in pod %s: %w", selected.Name, err)
	}

	return &SandboxTerminalResult{
		Sandbox:     name,
		Pod:         selected.Name,
		Container:   containerName,
		Command:     strings.Join(command, " "),
		Output:      output,
		ErrorOutput: errorOutput,
		ExecutedAt:  time.Now().UTC(),
	}, nil
}

type SandboxMetricsItem struct {
	Sandbox     string    `json:"sandbox"`
	Pod         string    `json:"pod"`
	CPUMilli    int64     `json:"cpuMilli"`
	MemoryBytes int64     `json:"memoryBytes"`
	MemoryMB    float64   `json:"memoryMB"`
	SampledAt   time.Time `json:"sampledAt"`
}

func pickSandboxContainerMetrics(podMetrics v1beta1.PodMetrics) (v1beta1.ContainerMetrics, bool) {
	for _, container := range podMetrics.Containers {
		if container.Name == "sandbox" {
			return container, true
		}
	}
	if len(podMetrics.Containers) == 0 {
		return v1beta1.ContainerMetrics{}, false
	}
	return podMetrics.Containers[0], true
}

func (s *Controller) SandboxMetrics(names []string) (data map[string]SandboxMetricsItem, err error) {
	data = make(map[string]SandboxMetricsItem)
	if len(names) == 0 {
		return data, nil
	}

	selectorString := fmt.Sprintf("sandbox in (%s)", strings.Join(names, ","))
	podMetricsList, err := s.MetricsClient.MetricsV1beta1().PodMetricses(config.Cfg.SandboxNamespace).List(context.TODO(), v1meta.ListOptions{LabelSelector: selectorString})
	if err != nil {
		return nil, fmt.Errorf("failed to list pod metrics: %w", err)
	}

	for _, podMetrics := range podMetricsList.Items {
		sandboxName := strings.TrimSpace(podMetrics.Labels["sandbox"])
		if sandboxName == "" {
			continue
		}

		container, ok := pickSandboxContainerMetrics(podMetrics)
		if !ok {
			continue
		}

		cpu := container.Usage[v1core.ResourceCPU]
		memory := container.Usage[v1core.ResourceMemory]
		sampledAt := podMetrics.Timestamp.Time.UTC()
		item := SandboxMetricsItem{
			Sandbox:     sandboxName,
			Pod:         podMetrics.Name,
			CPUMilli:    cpu.MilliValue(),
			MemoryBytes: memory.Value(),
			MemoryMB:    float64(memory.Value()) / (1024.0 * 1024.0),
			SampledAt:   sampledAt,
		}

		existing, exists := data[sandboxName]
		if exists && existing.SampledAt.After(item.SampledAt) {
			continue
		}
		data[sandboxName] = item
	}

	return data, nil
}

func (s *Controller) ExecCommandInPod(name string, cmd []string) (output string, outputErr string, err error) {
	return utils.ExecCommand(s.kclient, s.kcfg, config.Cfg.SandboxNamespace, name, "sandbox", cmd)
}

// CountSandboxes returns the number of non-pool sandboxes. When user is "",
// it counts across all users; otherwise it counts only the given user's
// sandboxes. Uses the informer cache and does not parse sandbox-data
// annotations, so it is cheap to call on hot paths (status / rate limit).
func (s *Controller) CountSandboxes(user string) (int, error) {
	sel := labels.Set{
		"owner":   "agent-sandbox",
		PoolLabel: "false",
	}
	if user != "" {
		sel[UserLabel] = user
	}
	rsList, err := rsclient.Get(s.rootCtx).Lister().List(sel.AsSelector())
	if err != nil {
		if user == "" {
			return 0, fmt.Errorf("failed to list replicasets: %w", err)
		}
		return 0, fmt.Errorf("failed to list replicasets for user %s: %w", MaskUserKey(user), err)
	}
	return len(rsList), nil
}

// CountByUserInCreate returns the number of the user's sandboxes whose RS is
// still in the Creating state. Used by the multi-instance-safe concurrency
// limit (we can't keep an in-memory counter when N replicas serve creates).
//
// Reads come from the informer cache, so this is cheap; the count is
// eventually consistent and may briefly under- or over-count by 1 around the
// moment a pod transitions to Ready.
func (s *Controller) CountByUserInCreate(user string) (int, error) {
	selector := labels.Set{
		"owner":   "agent-sandbox",
		UserLabel: user,
		PoolLabel: "false",
	}.AsSelector()
	rsList, err := rsclient.Get(s.rootCtx).Lister().List(selector)
	if err != nil {
		return 0, fmt.Errorf("failed to list replicasets for user %s: %w", MaskUserKey(user), err)
	}
	n := 0
	for _, rs := range rsList {
		if deriveSandboxStatus(rs) == Creating {
			n++
		}
	}
	return n, nil
}

func (s *Controller) CountAllByUser() (map[string]int, error) {
	selector := labels.Set{
		"owner":   "agent-sandbox",
		PoolLabel: "false",
	}.AsSelector()
	rsList, err := rsclient.Get(s.rootCtx).Lister().List(selector)
	if err != nil {
		return nil, fmt.Errorf("failed to list replicasets: %w", err)
	}

	counts := make(map[string]int)
	for _, rs := range rsList {
		if user, ok := rs.Labels[UserLabel]; ok && user != "" {
			counts[user]++
		}
	}
	return counts, nil
}
