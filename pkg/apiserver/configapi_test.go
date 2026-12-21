package apiserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

const cfgToken = "0123456789abcdef0123"

func configTestServer(t *testing.T) (*Server, *fake.Clientset, http.Handler) {
	t.Helper()
	data := map[string]string{
		config.ServerKey:  `{"internalToken": "` + cfgToken + `"}`,
		config.APIKeysKey: `[{"name": "alice", "key": "e2b_secret-key-1"}]`,
	}
	kube := fake.NewSimpleClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "cfg"}, Data: data})
	cur, err := config.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{token: cfgToken}
	s.cfgp.Store(cur)
	s.SetConfigStore(config.NewStore(kube, "ns", "cfg"))
	mux := http.NewServeMux()
	s.registerConfigAPI(mux)
	return s, kube, mux
}

func call(h http.Handler, method, path, body string, token bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token {
		req.Header.Set(workerapi.TokenHeader, cfgToken)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func cmData(t *testing.T, kube *fake.Clientset) map[string]string {
	t.Helper()
	cm, err := kube.CoreV1().ConfigMaps("ns").Get(context.Background(), "cfg", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return cm.Data
}

func TestConfigAPIAuthAndRead(t *testing.T) {
	_, _, h := configTestServer(t)
	if w := call(h, "GET", "/api/v1/config", "", false); w.Code != 401 {
		t.Fatalf("no token: %d", w.Code)
	}
	w := call(h, "GET", "/api/v1/config", "", true)
	if w.Code != 200 || strings.Contains(w.Body.String(), "secret-key") || !strings.Contains(w.Body.String(), "e2b_****") {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), cfgToken) {
		t.Fatal("internal token leaked")
	}
	if w := call(h, "GET", "/api/v1/config/runtime", "", true); w.Code != 200 || !strings.Contains(w.Body.String(), `"logLevel":"info"`) {
		t.Fatalf("runtime: %d %s", w.Code, w.Body)
	}
	if w := call(h, "GET", "/api/v1/config/templates/nope", "", true); w.Code != 404 {
		t.Fatalf("template 404: %d", w.Code)
	}
}

func TestConfigAPIReplace(t *testing.T) {
	_, kube, h := configTestServer(t)
	w := call(h, "PUT", "/api/v1/config/runtime", `{"logLevel": "debug"}`, true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"logLevel":"debug"`) {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	if d := cmData(t, kube); d[config.RuntimeKey] != `{"logLevel": "debug"}` || d[config.ServerKey] == "" {
		t.Fatalf("configmap: %v", d)
	}
	// Invalid edits (typo, bad value, empty) are rejected and change nothing.
	for _, body := range []string{`{"logLevl": "debug"}`, `{"logLevel": "loud"}`, ``, `{`, `null`, ` null `} {
		if w := call(h, "PUT", "/api/v1/config/runtime", body, true); w.Code != 400 {
			t.Fatalf("body %q: %d %s", body, w.Code, w.Body)
		}
	}
	if d := cmData(t, kube); d[config.RuntimeKey] != `{"logLevel": "debug"}` {
		t.Fatalf("invalid edit written: %v", d)
	}
}

func TestConfigAPITemplates(t *testing.T) {
	_, kube, h := configTestServer(t)
	tpl := `{"image": "img", "limits": {"cpu": "1", "memory": "1Gi"}}`
	if w := call(h, "PUT", "/api/v1/config/templates/big", tpl, true); w.Code != 200 {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	d := cmData(t, kube)
	if !strings.Contains(d[config.TemplatesKey], `"big"`) || !strings.Contains(d[config.TemplatesKey], `"base"`) {
		t.Fatalf("defaults not kept next to the new one: %s", d[config.TemplatesKey])
	}
	for _, n := range []string{"has%20space", "-lead", "a%2Fb", strings.Repeat("x", 64)} {
		if w := call(h, "PUT", "/api/v1/config/templates/"+n, tpl, true); w.Code != 400 {
			t.Fatalf("name %q: %d", n, w.Code)
		}
	}
	if w := call(h, "PUT", "/api/v1/config/templates/bad", `{"image": ""}`, true); w.Code != 400 {
		t.Fatalf("invalid template: %d", w.Code)
	}
	if w := call(h, "DELETE", "/api/v1/config/templates/nope", "", true); w.Code != 404 {
		t.Fatalf("delete missing: %d", w.Code)
	}
	if w := call(h, "DELETE", "/api/v1/config/templates/base", "", true); w.Code != 400 {
		t.Fatalf("the default template cannot go: %d", w.Code)
	}
	if w := call(h, "DELETE", "/api/v1/config/templates/big", "", true); w.Code != 200 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if d := cmData(t, kube); strings.Contains(d[config.TemplatesKey], `"big"`) {
		t.Fatalf("not deleted: %s", d[config.TemplatesKey])
	}
}

func TestConfigAPIKeys(t *testing.T) {
	_, kube, h := configTestServer(t)
	if w := call(h, "PUT", "/api/v1/config/apikeys/bob", `{"key": "e2b_bob-secret-key"}`, true); w.Code != 200 || strings.Contains(w.Body.String(), "bob-secret") {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	if d := cmData(t, kube); !strings.Contains(d[config.APIKeysKey], "bob-secret-key") || !strings.Contains(d[config.APIKeysKey], "alice") {
		t.Fatalf("configmap: %s", d[config.APIKeysKey])
	}
	// A duplicate key under another name is rejected by the whole-config validation.
	if w := call(h, "PUT", "/api/v1/config/apikeys/carol", `{"key": "e2b_bob-secret-key"}`, true); w.Code != 400 {
		t.Fatalf("duplicate key: %d %s", w.Code, w.Body)
	}
	if w := call(h, "DELETE", "/api/v1/config/apikeys/nobody", "", true); w.Code != 404 {
		t.Fatalf("delete missing: %d", w.Code)
	}
	for _, n := range []string{"bob", "alice"} {
		if w := call(h, "DELETE", "/api/v1/config/apikeys/"+n, "", true); w.Code != 200 {
			t.Fatalf("delete %s: %d %s", n, w.Code, w.Body)
		}
	}
	if d := cmData(t, kube); d[config.APIKeysKey] != "[]" {
		t.Fatalf("configmap: %s", d[config.APIKeysKey])
	}
}

func TestConfigAPIReadOnly(t *testing.T) {
	s, _, h := configTestServer(t)
	s.SetConfigStore(nil)
	if w := call(h, "PUT", "/api/v1/config/runtime", `{}`, true); w.Code != 501 {
		t.Fatalf("no store: %d", w.Code)
	}
}
