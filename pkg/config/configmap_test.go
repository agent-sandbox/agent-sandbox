package config

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const testServer = `{"internalToken": "0123456789abcdef0123"}`

// data is a valid ConfigMap with extra keys merged in.
func data(kv ...string) map[string]string {
	d := map[string]string{ServerKey: testServer, APIKeysKey: `[{"name": "alice", "key": "k1"}]`}
	for i := 0; i < len(kv); i += 2 {
		d[kv[i]] = kv[i+1]
	}
	return d
}

func cm(d map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "cfg"}, Data: d}
}

func TestParse(t *testing.T) {
	c, err := Parse(map[string]string{ServerKey: testServer})
	if err != nil || c.Templates["base"].Image == "" || c.LogLevel != "info" || len(c.APIKeys) != 0 {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = Parse(data(
		RuntimeKey, `{"defaultTemplate": "x", "logLevel": "debug"}`,
		WorkerScalerKey, `{"pools": [{"name": "p"}]}`,
		TemplatesKey, `{"x": {"image": "i", "limits": {"cpu": "1", "memory": "1Gi"}, "metadata": {"k": "v"}}}`,
		APIKeysKey, `[{"name": "e2e", "key": "e2b_k1", "metadata": {"team": "t"}}]`))
	if err != nil {
		t.Fatal(err)
	}
	// templates.json replaces the default set; untouched runtime fields keep their defaults.
	if _, ok := c.Templates["base"]; ok || c.Templates["x"].Metadata["k"] != "v" || c.WorkerScaler.Pools[0].TargetUtilization != 60 ||
		c.LogLevel != "debug" || c.MaxTimeoutSeconds != 3600 || c.APIKeys[0].Metadata["team"] != "t" {
		t.Fatalf("%+v", c)
	}
	for name, bad := range map[string]map[string]string{
		"no server.json":   {},
		"placeholder":      {ServerKey: `{"internalToken": "REPLACE_ME_REPLACE_ME"}`},
		"old key":          data("config.json", "{}"),
		"unknown key":      data("extra.json", "{}"),
		"unknown field":    data(RuntimeKey, `{"templatez": 1}`),
		"trailing data":    data(RuntimeKey, `{} {}`),
		"field elsewhere":  data(RuntimeKey, `{"listen": ":1"}`),
		"strategy":         data(RuntimeKey, `{"scheduler": {"strategy": "Random", "topK": 1, "maxAttempts": 1}}`),
		"createTimeout":    data(RuntimeKey, `{"createTimeout": "0s"}`),
		"logLevel":         data(RuntimeKey, `{"logLevel": "trace"}`),
		"defaultTemplate":  data(RuntimeKey, `{"defaultTemplate": "nope"}`),
		"duplicate pool":   data(WorkerScalerKey, `{"pools": [{"name": "p"}, {"name": "p"}]}`),
		"min > max":        data(WorkerScalerKey, `{"pools": [{"name": "p", "minWorkers": 3, "maxWorkers": 2}]}`),
		"key without name": data(APIKeysKey, `[{"key": "k1"}]`),
		"long name":        data(APIKeysKey, `[{"name": "abcdefghijk", "key": "k1"}]`),
		"duplicate name":   data(APIKeysKey, `[{"name": "a", "key": "k1"}, {"name": "a", "key": "k2"}]`),
		"duplicate key":    data(APIKeysKey, `[{"name": "a", "key": "k1"}, {"name": "b", "key": "e2b_k1"}]`),
		"placeholder key":  data(APIKeysKey, `[{"name": "a", "key": "REPLACE_ME"}]`),
	} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Errors name the key.
	if _, err := Parse(data(APIKeysKey, `[{"key": "k1"}]`)); err == nil || !strings.HasPrefix(err.Error(), APIKeysKey) {
		t.Errorf("error without the key: %v", err)
	}
}

func TestWatchConfigMap(t *testing.T) {
	tpl := func(img string) string {
		return `{"base": {"image": "` + img + `", "limits": {"cpu": "1", "memory": "1Gi"}}}`
	}
	kube := fake.NewSimpleClientset(cm(data(TemplatesKey, tpl("a"))))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan *APIServer, 4)
	cur, err := WatchConfigMap(ctx, kube, "ns", "cfg", func(c *APIServer) { got <- c })
	if err != nil || cur.Templates["base"].Image != "a" || cur.Namespace != "ns" || cur.APIKeys[0].Name != "alice" {
		t.Fatalf("initial %+v %v", cur, err)
	}
	cms := kube.CoreV1().ConfigMaps("ns")
	cms.Update(ctx, cm(data(TemplatesKey, tpl("b"))), metav1.UpdateOptions{})
	select {
	case c := <-got:
		if c.Templates["base"].Image != "b" || c.Namespace != "ns" {
			t.Fatalf("reloaded %+v", c.Templates["base"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("update not seen")
	}
	// Only apiKeys.json changed: still a change.
	cms.Update(ctx, cm(data(TemplatesKey, tpl("b"), APIKeysKey, `[{"name": "alice", "key": "k1"}, {"name": "bob", "key": "k2"}]`)), metav1.UpdateOptions{})
	select {
	case c := <-got:
		if len(c.APIKeys) != 2 {
			t.Fatalf("keys %+v", c.APIKeys)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("apiKeys.json change not seen")
	}
	// Invalid as a whole: a valid key change next to a broken template is not applied either.
	cms.Update(ctx, cm(data(TemplatesKey, `{"base": {"limits": {"cpu": "1"}}}`, APIKeysKey, `[]`)), metav1.UpdateOptions{})
	select {
	case c := <-got:
		t.Fatalf("invalid config applied: %+v", c.Templates)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestWatchConfigMapRequired(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := WatchConfigMap(ctx, fake.NewSimpleClientset(), "ns", "cfg", func(*APIServer) {}); err == nil {
		t.Fatal("missing ConfigMap accepted (it holds the credentials)")
	}
}
