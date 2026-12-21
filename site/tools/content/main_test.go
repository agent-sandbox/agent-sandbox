package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGenerate(t *testing.T) {
	repo := t.TempDir()
	write(t, repo, "docs/not-on-site.md", "# Not on the site\n")
	write(t, repo, "docs/install.md", "# Install\n\nInstall it.\n")
	write(t, repo, "docs/guides/01-first-steps.md", "---\ndescription: \"From the front matter.\"\n---\n# First steps\n\nBody text.\n")
	write(t, repo, "docs/guides/02-more.md", "---\nslug: extra\n---\n# More\n\nSee [the doc](install.md) now.\n")
	write(t, repo, "docs/guides/notes.txt", "ignored")
	write(t, repo, "docs/guides/sub/deep.md", "# Deep\n")
	write(t, repo, "docs/site.json", `{"sections":[
	  {"slug":"start","title":"Start","description":"Start here.","docs":[
	    {"path":"docs/install.md","slug":"setup","desc":"Set it up."},
	    {"path":"docs/guides"}]}]}`)
	out := filepath.Join(t.TempDir(), "content")
	if err := generate(repo, filepath.Join(repo, "docs", "site.json"), out); err != nil {
		t.Fatal(err)
	}

	setup := read(t, out, "docs/start/setup.md")
	for _, want := range []string{`title: "Install"`, `description: "Set it up."`, `repo_source: "docs/install.md"`, `weight: 1`, "include-file"} {
		if !strings.Contains(setup, want) {
			t.Errorf("setup.md lacks %q:\n%s", want, setup)
		}
	}
	first := read(t, out, "docs/start/first-steps.md")
	if !strings.Contains(first, `description: "From the front matter."`) || !strings.Contains(first, `title: "First steps"`) || !strings.Contains(first, "weight: 2") {
		t.Errorf("first-steps.md:\n%s", first)
	}
	extra := read(t, out, "docs/start/extra.md")
	if !strings.Contains(extra, `description: "See the doc now."`) || !strings.Contains(extra, "weight: 3") {
		t.Errorf("extra.md:\n%s", extra)
	}
	for _, gone := range []string{"docs/start/not-on-site.md", "docs/start/notes.md", "docs/start/deep.md"} {
		if _, err := os.Stat(filepath.Join(out, gone)); err == nil {
			t.Errorf("%s was written", gone)
		}
	}
}

func TestGenerateErrors(t *testing.T) {
	for name, tc := range map[string]struct{ conf, want string }{
		"missing file":  {`{"sections":[{"slug":"a","title":"A","docs":[{"path":"docs/nope.md"}]}]}`, "nope.md"},
		"same slug":     {`{"sections":[{"slug":"a","title":"A","docs":[{"path":"docs/x.md"},{"path":"docs/g"}]}]}`, "same slug"},
		"dir with slug": {`{"sections":[{"slug":"a","title":"A","docs":[{"path":"docs/g","slug":"s"}]}]}`, "directory"},
		"two sections":  {`{"sections":[{"slug":"a","title":"A"},{"slug":"a","title":"B"}]}`, "twice"},
		"unknown key":   {`{"sections":[{"slug":"a","title":"A","doc":[]}]}`, "unknown field"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			write(t, repo, "docs/x.md", "# X\n")
			write(t, repo, "docs/g/x.md", "# Also X\n")
			write(t, repo, "docs/site.json", tc.conf)
			err := generate(repo, filepath.Join(repo, "docs", "site.json"), filepath.Join(t.TempDir(), "c"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error with %q", err, tc.want)
			}
		})
	}
}

func TestInferDescription(t *testing.T) {
	body := "# T\n\n> See the [index](README.md) for all documents.\n\nFirst [link](x.md) line\ncontinues.\n\nSecond.\n"
	if got, want := inferDescription(body), "First link line continues."; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
