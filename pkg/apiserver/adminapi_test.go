package apiserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	"github.com/agent-sandbox/agent-sandbox/pkg/leader"
	"github.com/agent-sandbox/agent-sandbox/pkg/workerapi"
)

func TestAdminSandboxes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := config.DefaultAPIServer()
	cfg.Namespace = "ns"
	s := New(cfg, fake.NewSimpleClientset(), nil, cfgToken, leader.New(fake.NewSimpleClientset(), "ns", "l", "me"))
	if err := s.records.Start(ctx); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i := 0; i < 5; i++ { // two share a start time: the ID breaks the tie
		ts := base.Add(time.Duration(i/2) * time.Second)
		key, tpl := "alice", "base"
		if i%2 == 1 {
			key, tpl = "bob", "big"
		}
		r := &SandboxRecord{SandboxID: fmt.Sprintf("%s-abcdefghijkl-%012d", key, i), Owner: "o-" + key, KeyName: key,
			Template: tpl, Worker: "w-gone", State: workerapi.StateRunning, StartedAt: ts, LastActiveAt: ts,
			Metadata: map[string]string{"env": "t"}, EnvdAccessToken: "secret"}
		if err := s.records.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	for deadline := time.Now().Add(3 * time.Second); len(s.records.List(nil)) != 5; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("cache not synced")
		}
	}
	mux := http.NewServeMux()
	s.registerAdminAPI(mux)

	if w := call(mux, "GET", "/admin/v1/sandboxes", "", false); w.Code != 401 {
		t.Fatalf("no token: %d", w.Code)
	}
	list := func(query string) (AdminSandboxList, int) {
		w := call(mux, "GET", "/admin/v1/sandboxes"+query, "", true)
		var l AdminSandboxList
		_ = json.Unmarshal(w.Body.Bytes(), &l)
		if strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "o-alice") {
			t.Fatal("token or owner leaked")
		}
		return l, w.Code
	}

	// Pages cover everything once, in order.
	var ids []string
	for page, want := 1, []int{2, 2, 1}; page <= 3; page++ {
		l, code := list(fmt.Sprintf("?pageSize=2&page=%d", page))
		if code != 200 || l.Total != 5 || l.Page != page || l.PageSize != 2 || len(l.Items) != want[page-1] {
			t.Fatalf("page %d: %d %+v", page, code, l)
		}
		for _, it := range l.Items {
			ids = append(ids, it.SandboxID)
		}
	}
	// Ordered by start time, then ID (i and i+1 share a start time for even i).
	for i, id := range ids {
		if !strings.HasSuffix(id, fmt.Sprintf("-%012d", i)) {
			t.Fatalf("not ordered or repeated: %v", ids)
		}
	}
	if l, _ := list("?page=4&pageSize=2"); l.Total != 5 || l.Items == nil || len(l.Items) != 0 {
		t.Fatalf("past the end: %+v", l)
	}
	if l, _ := list(""); l.Page != 1 || l.PageSize != 30 || len(l.Items) != 5 {
		t.Fatalf("defaults: %+v", l)
	}
	if l, _ := list("?keyName=bob"); l.Total != 2 || len(l.Items) != 2 {
		t.Fatalf("keyName: %+v", l)
	}
	if l, _ := list("?template=base&metadata=env%3Dt"); l.Total != 3 {
		t.Fatalf("template+metadata: %+v", l)
	}
	if l, _ := list("?worker=nope"); l.Total != 0 {
		t.Fatalf("worker: %+v", l)
	}
	for _, q := range []string{"?pageSize=0", "?pageSize=101", "?pageSize=x", "?page=0", "?page=-1", "?page=x"} {
		if _, code := list(q); code != 400 {
			t.Fatalf("%s: %d", q, code)
		}
	}

	if w := call(mux, "GET", "/admin/v1/sandboxes/"+ids[0], "", true); w.Code != 200 {
		t.Fatalf("get: %d", w.Code)
	}
	if w := call(mux, "GET", "/admin/v1/sandboxes/nope", "", true); w.Code != 404 {
		t.Fatalf("get missing: %d", w.Code)
	}
	if w := call(mux, "DELETE", "/admin/v1/sandboxes/nope", "", true); w.Code != 404 {
		t.Fatalf("delete missing: %d", w.Code)
	}
	// Its Worker is not there: the sandbox counts as lost, the record is dropped.
	if w := call(mux, "DELETE", "/admin/v1/sandboxes/"+ids[0], "", true); w.Code != 204 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if r, _ := s.records.Get(ctx, ids[0]); r != nil {
		t.Fatal("record kept")
	}
}
