package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The reference files in docs/config list every field: they must parse.
func TestReferenceConfigs(t *testing.T) {
	data := map[string]string{}
	for _, k := range configMapKeys {
		b, err := os.ReadFile(filepath.Join("../../docs/config/apiserver", k))
		if err != nil {
			t.Fatal(err)
		}
		data[k] = string(b)
	}
	c, err := Parse(data)
	if err != nil {
		t.Fatalf("docs/config/apiserver: %v", err)
	}
	d := DefaultAPIServer()
	if c.Listen != d.Listen || c.LeaderLeaseName != d.LeaderLeaseName || c.Runtime != d.Runtime {
		t.Fatalf("docs/config/apiserver defaults drifted:\n%+v\n%+v", c.Runtime, d.Runtime)
	}
	if len(c.APIKeys) == 0 || c.Templates["base"].Metadata == nil {
		t.Fatalf("examples lost: %+v", c.APIKeys)
	}
	// The Workerlet reads the token from the mounted server.json.
	if tok, err := ReadTokenFile("../../docs/config/apiserver/server.json"); err != nil || tok != c.InternalToken {
		t.Fatalf("token from server.json: %v", err)
	}
}

// Every environment variable Workerlet reads is documented in env.md.
func TestEnvDocumented(t *testing.T) {
	b, err := os.ReadFile("../../docs/config/env.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range WorkerletEnvNames {
		if !bytes.Contains(b, []byte("`"+name+"`")) {
			t.Errorf("docs/config/env.md does not document %s", name)
		}
	}
}
