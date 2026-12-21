# Agent-Sandbox website

The project website at https://agent-sandbox.github.io, built with [Hugo](https://gohugo.io/) and the [Docsy](https://www.docsy.dev/) theme. The layouts, styles and scripts come from the [Agent Substrate website](https://github.com/agent-substrate/substrate/tree/main/site) (Apache 2.0), with new content and the colors of the abyss theme of the UI.

## Build locally

You need:

- Go. `site.sh` runs the content generator with it, and Hugo uses it to fetch Docsy as a Hugo module. `hugo.sh` downloads the pinned Hugo and Dart Sass into `site/.bin/` on first use.
- Node.js 22 or later and npm, only for production builds (PostCSS).

```shell
site/site.sh serve   # live-reloading dev server at http://localhost:1313/
site/site.sh build   # production build into site/public/
```

## Docs

The docs are written in `docs/` and shown on the site under `/docs/`. `docs/site.json` lists the sections of the site and the docs in each section. A doc that it does not list is not on the site.

```json
{
  "sections": [
    {
      "slug": "get-started",
      "title": "Get Started",
      "description": "Shown on the section page.",
      "docs": [
        { "path": "docs/install.md", "slug": "install", "desc": "Card text." },
        { "path": "docs/guides" }
      ]
    }
  ]
}
```

An entry is a file or a directory. A directory stands for the Markdown files in it, in file name order; its subdirectories are not included. A file takes its title from its first heading. The slug, in order, is the entry's `slug`, the `slug` in the front matter of the doc, or the file name without its number prefix and `.md`. The card text is the entry's `desc`, the `description` in the front matter of the doc, or the first paragraph of the doc.

`site.sh` writes a stub page for each doc into `site/content/docs/` with `go run ./tools/content`, and the stub includes the doc from `docs/` (`hugo.yaml` mounts `docs/` for this). Links between docs, and to other files in the repository, are rewritten when the page is built: a link to a doc on the site goes to its page, any other link goes to the file on GitHub. The stubs are generated once, so run `site/site.sh content` after adding a doc or changing `docs/site.json` while `serve` is running. The search box is off.

The navbar, the home page, the footer and the 404 page link to docs through the `doc-url.html` partial, which gives the page of a doc and falls back to its file on GitHub. `/llms.txt` lists the raw Markdown files on GitHub.

## Home page

The home page is `layouts/_shortcodes/home.html`.

The hero picture is drawn on a canvas by `assets/js/hero-scene.js`, after the layout of the README hero image: agents call the ApiServer, which runs sandboxes on the Workers of a Worker Pool. A second, fainter pool under it shows that there can be more than one. All shapes, positions and labels are in that file.

Its animations loop and are all computed from one clock, so nothing builds up over time:

- The beams flow. Requests run as light dots from a random agent through the ApiServer to a random Ready Worker. The agents blink.
- One sandbox at a time glows as if in use, goes idle (dashed), is removed, and flies back in from the left.
- worker-06's sandboxes end and the Worker goes. worker-03 (Pending) moves into its place and back, and worker-06 returns.

Workers, sandboxes, the ApiServer and the agents lift and brighten under the pointer. The animations play for every visitor, also with the system reduce-motion setting on. The canvas repaints only while on screen. Halos and light dots are drawn once into small images and reused, so a frame costs well under a millisecond of script time.

The hero background is `assets/js/hero-dither.js`: a WebGL shader draws dithered bands that hang from the top of the hero, densest at the top and fading out downward, in 3 px cells (2 px on small screens). The bands drift slowly and bulge a little under the pointer. Lower down they sink almost into the background. They are redrawn 5 times a second, only while the hero is on screen. Without WebGL, the hero keeps its plain background.

The numbers on the home page come from the TPM 1000 benchmark: a 14-CPU / 110 GiB Worker per node, the `base` template at 0.13 CPU / 512 MiB requested, and 1000 sandboxes created a minute.

## Theme

`assets/scss/_variables_project.scss` sets the palette: daisyUI's abyss theme converted to sRGB. `assets/scss/_styles_project.scss` holds the dark theme layered over Docsy, and the styles of the home page at the end.
