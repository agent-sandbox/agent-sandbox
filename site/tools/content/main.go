// Command content writes the Hugo content stubs for the website.
//
// The docs stay in docs/ at the repository root, and docs/site.json says
// which of them are on the site and under which section. For each doc it
// lists, this command writes a stub page under --out that names the doc in
// repo_source; the include-file shortcode renders the doc itself. A doc that
// site.json does not list is not on the site.
//
// An entry in site.json is a file or a directory. A directory stands for the
// Markdown files in it (not those in its subdirectories), in file name order.
// The slug of a page is, first one that is set: the entry's slug, the slug in
// the front matter of the doc, the file name without its number prefix and
// ".md". The card text is the entry's desc, the description in the front
// matter of the doc, the first paragraph of the doc.
//
// Run it from site/: go run ./tools/content --out content
package main

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type entry struct {
	Path string `json:"path"` // a file or a directory, from the repository root
	Slug string `json:"slug"` // files only
	Desc string `json:"desc"` // files only
}

type section struct {
	Slug        string  `json:"slug"`
	Title       string  `json:"title"`
	Description string  `json:"description"`
	Docs        []entry `json:"docs"`
}

type siteFile struct {
	Sections []section `json:"sections"`
}

// page is one doc on the site.
type page struct {
	Path, Slug, Desc, Body string
}

var (
	h1RE     = regexp.MustCompile(`(?m)^# +([^\n]+)$`)
	numberRE = regexp.MustCompile(`^\d+ +`)
	prefixRE = regexp.MustCompile(`^\d+-`)
	linkRE   = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	fmRE     = regexp.MustCompile(`\A---\n((?s:.*?)\n)?---\n`)
)

func main() {
	repo := flag.String("repo", "..", "Path to the repository root.")
	out := flag.String("out", "", "Path to the Hugo content directory to generate.")
	conf := flag.String("config", "", "Path to site.json. Default: docs/site.json in the repository.")
	flag.Parse()
	if *out == "" {
		fmt.Fprintln(os.Stderr, "content: --out is required")
		os.Exit(2)
	}
	if *conf == "" {
		*conf = filepath.Join(*repo, "docs", "site.json")
	}
	if err := generate(*repo, *conf, *out); err != nil {
		fmt.Fprintf(os.Stderr, "content: %v\n", err)
		os.Exit(1)
	}
}

func generate(repoDir, confPath, outDir string) error {
	raw, err := os.ReadFile(confPath)
	if err != nil {
		return err
	}
	var conf siteFile
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&conf); err != nil {
		return fmt.Errorf("%s: %w", confPath, err)
	}
	pages := make([][]page, len(conf.Sections))
	seen := map[string]bool{}
	for i, s := range conf.Sections {
		if s.Slug == "" || s.Title == "" {
			return fmt.Errorf("%s: a section needs a slug and a title", confPath)
		}
		if seen[s.Slug] {
			return fmt.Errorf("%s: section slug %q is used twice", confPath, s.Slug)
		}
		seen[s.Slug] = true
		if pages[i], err = expand(repoDir, s); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(outDir); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(outDir, "_index.md"), "---\ntitle: \"Agent-Sandbox\"\nlinkTitle: \"Agent-Sandbox\"\n---\n\n{{< home >}}\n"); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(outDir, "docs", "_index.md"), frontMatter(map[string]any{
		"title":       "Documentation",
		"linkTitle":   "Documentation",
		"description": "Install, use, operate and understand Agent-Sandbox.",
		"weight":      20,
	})); err != nil {
		return err
	}
	for i, s := range conf.Sections {
		if err := writeFile(filepath.Join(outDir, "docs", s.Slug, "_index.md"), frontMatter(map[string]any{
			"title":       s.Title,
			"linkTitle":   s.Title,
			"description": s.Description,
			"weight":      i + 1,
		})); err != nil {
			return err
		}
		for j, p := range pages[i] {
			title := inferTitle(p.Body, p.Slug)
			fm := map[string]any{
				"title":       title,
				"linkTitle":   numberRE.ReplaceAllString(title, ""),
				"weight":      j + 1,
				"repo_source": p.Path,
			}
			if p.Desc != "" {
				fm["description"] = p.Desc
			}
			if err := writeFile(filepath.Join(outDir, "docs", s.Slug, p.Slug+".md"), frontMatter(fm)+"\n{{% include-file %}}\n"); err != nil {
				return err
			}
		}
	}
	return nil
}

// expand returns the pages of a section, with directories expanded.
func expand(repoDir string, s section) ([]page, error) {
	var pages []page
	slugs := map[string]string{}
	add := func(e entry, rel string) error {
		body, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		fm := docFrontMatter(string(body))
		p := page{
			Path: rel,
			Slug: cmp.Or(e.Slug, fm["slug"], prefixRE.ReplaceAllString(strings.TrimSuffix(path.Base(rel), ".md"), "")),
			Desc: cmp.Or(e.Desc, fm["description"], inferDescription(string(body))),
			Body: string(body),
		}
		if other, ok := slugs[p.Slug]; ok {
			return fmt.Errorf("section %q: %s and %s have the same slug %q", s.Slug, other, rel, p.Slug)
		}
		slugs[p.Slug] = rel
		pages = append(pages, p)
		return nil
	}
	for _, e := range s.Docs {
		rel := path.Clean(e.Path)
		info, err := os.Stat(filepath.Join(repoDir, filepath.FromSlash(rel)))
		if err != nil {
			return nil, fmt.Errorf("section %q: %w", s.Slug, err)
		}
		if !info.IsDir() {
			if err := add(e, rel); err != nil {
				return nil, err
			}
			continue
		}
		if e.Slug != "" || e.Desc != "" {
			return nil, fmt.Errorf("section %q: %s is a directory, so it cannot have a slug or a desc", s.Slug, rel)
		}
		files, err := os.ReadDir(filepath.Join(repoDir, filepath.FromSlash(rel)))
		if err != nil {
			return nil, err
		}
		for _, f := range files { // ReadDir sorts by file name
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".md") {
				continue
			}
			if err := add(entry{}, path.Join(rel, f.Name())); err != nil {
				return nil, err
			}
		}
	}
	return pages, nil
}

// docFrontMatter returns the "key: value" lines of the front matter of a doc,
// which GitHub shows as a table. Values may be quoted.
func docFrontMatter(body string) map[string]string {
	fm := map[string]string{}
	m := fmRE.FindStringSubmatch(body)
	if m == nil {
		return fm
	}
	for _, line := range strings.Split(m[1], "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || strings.HasPrefix(k, " ") || strings.HasPrefix(k, "#") {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		fm[strings.TrimSpace(k)] = v
	}
	return fm
}

// frontMatter writes YAML front matter. JSON values are valid YAML, so each
// value is written as JSON to get the quoting right.
func frontMatter(fm map[string]any) string {
	keys := make([]string, 0, len(fm))
	for k := range fm {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	b.WriteString("---\n")
	for _, k := range keys {
		v, _ := json.Marshal(fm[k])
		fmt.Fprintf(&b, "%s: %s\n", k, v)
	}
	b.WriteString("---\n")
	return b.String()
}

func inferTitle(body, fallback string) string {
	body = fmRE.ReplaceAllString(body, "")
	if m := h1RE.FindStringSubmatch(body); m != nil {
		if t := strings.TrimSpace(strings.ReplaceAll(m[1], "`", "")); t != "" {
			return t
		}
	}
	return fallback
}

// inferDescription returns the first plain paragraph before the first
// section of the doc, skipping headings, quotes (the "See the index" note),
// lists, tables and code.
func inferDescription(body string) string {
	body = fmRE.ReplaceAllString(body, "")
	var para []string
	inCode := false
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			continue
		}
		if strings.HasPrefix(t, "## ") {
			break // only the text before the first section
		}
		if t == "" {
			if len(para) > 0 {
				break
			}
			continue
		}
		if strings.HasPrefix(t, "#") || strings.HasPrefix(t, "|") || strings.HasPrefix(t, ">") || strings.HasPrefix(t, "<") || strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") {
			if len(para) > 0 {
				break
			}
			continue
		}
		para = append(para, t)
	}
	// Links in a description point relative to the doc, which is wrong on
	// the section page: keep only their text.
	return linkRE.ReplaceAllString(strings.Join(para, " "), "$1")
}

func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}
