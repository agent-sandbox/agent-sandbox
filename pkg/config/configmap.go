package config

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

// Keys of the ConfigMap agent-sandbox-apiserver, one JSON document each.
// A missing key keeps the program defaults of its part, except server.json,
// which holds the required internal token.
const (
	ServerKey       = "server.json"
	RuntimeKey      = "runtime.json"
	TemplatesKey    = "templates.json"
	WorkerScalerKey = "workerScaler.json"
	APIKeysKey      = "apiKeys.json"
)

var configMapKeys = []string{ServerKey, RuntimeKey, TemplatesKey, WorkerScalerKey, APIKeysKey}

// replacedKeys are the keys of the former layout, reported instead of being
// ignored, so an old ConfigMap fails loudly.
var replacedKeys = map[string]string{
	"config.json":    "server.json, runtime.json, templates.json and workerScaler.json",
	"api-keys":       "apiKeys.json",
	"internal-token": "server.json (internalToken)",
}

// Parse builds a configuration from the ConfigMap data: program defaults,
// overlaid key by key (unknown keys and fields are errors, so a typo is not
// silently ignored), then validated as a whole.
func Parse(data map[string]string) (*APIServer, error) {
	for k := range data {
		if to, ok := replacedKeys[k]; ok {
			return nil, fmt.Errorf("key %s is no longer read: use %s (docs/config)", k, to)
		}
		if !slices.Contains(configMapKeys, k) {
			return nil, fmt.Errorf("unknown key %s: want one of %s", k, strings.Join(configMapKeys, ", "))
		}
	}
	c := DefaultAPIServer()
	parts := map[string]any{ServerKey: &c.Server, RuntimeKey: &c.Runtime, TemplatesKey: &c.Templates,
		WorkerScalerKey: &c.WorkerScaler, APIKeysKey: &c.APIKeys}
	for _, k := range configMapKeys {
		doc := strings.TrimSpace(data[k])
		if doc == "" {
			continue
		}
		if k == TemplatesKey {
			// Replaces the default set instead of being merged into it (json
			// decodes into an existing map by adding keys).
			c.Templates = nil
		}
		dec := json.NewDecoder(strings.NewReader(doc))
		dec.DisallowUnknownFields()
		if err := dec.Decode(parts[k]); err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		if dec.More() {
			return nil, fmt.Errorf("%s: unexpected data after the JSON document", k)
		}
	}
	if err := c.Server.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", ServerKey, err)
	}
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	c.source = sourceOf(data)
	return c, nil
}

// sourceOf is what a change is detected on: every key, in a fixed order.
func sourceOf(data map[string]string) []byte {
	var b bytes.Buffer
	for _, k := range configMapKeys {
		b.WriteString(data[k])
		b.WriteByte(0)
	}
	return b.Bytes()
}

// ApplyDefaults fills per-pool defaults (docs/06-workerscaler.md §1).
func (c *APIServer) ApplyDefaults() {
	for i := range c.WorkerScaler.Pools {
		p := &c.WorkerScaler.Pools[i]
		if p.ScaleDownUnneededTime.Duration <= 0 {
			p.ScaleDownUnneededTime.Duration = 10 * time.Minute
		}
		if p.TargetUtilization <= 0 || p.TargetUtilization > 100 {
			p.TargetUtilization = 60
		}
	}
	if c.WorkerScaler.Interval.Duration <= 0 {
		c.WorkerScaler.Interval.Duration = 10 * time.Second
	}
}

// restartOnly lists the server.json settings, read once at startup: a change is logged and
// takes effect at the next restart.
func restartOnly(old, cur *APIServer) []string {
	var changed []string
	for name, diff := range map[string]bool{
		"listen": old.Listen != cur.Listen,
		// Workerlets read it at startup too: change both together (docs/config/README.md).
		"internalToken":   old.InternalToken != cur.InternalToken,
		"leaderLeaseName": old.LeaderLeaseName != cur.LeaderLeaseName,
	} {
		if diff {
			changed = append(changed, name)
		}
	}
	return changed
}

// WatchConfigMap loads the ApiServer configuration from ConfigMap
// namespace/name and keeps watching it: every valid change is passed to
// apply within moments of the edit. The ConfigMap is required (server.json
// holds the internal token); other missing keys keep the program defaults.
// An invalid edit is logged and ignored as a whole (the running
// configuration stays); at startup it is an error. Deleting the ConfigMap
// keeps the running configuration.
func WatchConfigMap(ctx context.Context, kube kubernetes.Interface, namespace, name string, apply func(*APIServer)) (*APIServer, error) {
	f := informers.NewSharedInformerFactoryWithOptions(kube, 0, informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("metadata.name", name).String()
		}))
	inf := f.Core().V1().ConfigMaps()
	lister := inf.Lister()
	informer := inf.Informer()
	f.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		return nil, fmt.Errorf("configmap %s/%s: cache sync failed", namespace, name)
	}
	cm, err := lister.ConfigMaps(namespace).Get(name)
	if err != nil {
		// Required: it holds the API keys and the internal token.
		return nil, fmt.Errorf("configmap %s/%s: %w", namespace, name, err)
	}
	cur, err := Parse(cm.Data)
	if err != nil {
		return nil, fmt.Errorf("configmap %s/%s: %w", namespace, name, err)
	}
	cur.Namespace = namespace

	update := func(obj any) {
		cm, ok := obj.(*corev1.ConfigMap)
		if !ok {
			return
		}
		data := sourceOf(cm.Data)
		if bytes.Equal(data, cur.source) {
			return // replayed or unrelated change
		}
		next, err := Parse(cm.Data)
		if err != nil {
			slog.Error("config changed but is invalid; keeping the running configuration", "configmap", namespace+"/"+name, "err", err)
			cur.source = data // do not log the same bad document again
			return
		}
		next.Namespace = namespace
		if ro := restartOnly(cur, next); len(ro) > 0 {
			slog.Warn("config: these settings take effect only after a restart", "settings", ro)
		}
		cur = next
		apply(next)
		slog.Info("config reloaded", "configmap", namespace+"/"+name, "templates", len(next.Templates),
			"pools", len(next.WorkerScaler.Pools), "workerScaler", next.WorkerScaler.Enabled, "apiKeys", len(next.APIKeys))
	}
	_, err = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    update,
		UpdateFunc: func(_, obj any) { update(obj) },
		DeleteFunc: func(any) {
			slog.Warn("configmap deleted; keeping the running configuration", "configmap", namespace+"/"+name)
		},
	})
	return cur, err
}
