#!/usr/bin/env bash
# Serves or builds the website. See site/README.md.
#
#   site/site.sh serve     live-reloading dev server at http://localhost:1313/
#   site/site.sh build     production build into site/public/
#   site/site.sh content   generate site/content/ from docs/
#
# Needs Go; build also needs npm, for PostCSS. Runs the pinned Hugo with
# site/hugo.sh. Set HUGO to use another hugo binary.

set -o errexit -o nounset -o pipefail

SITE="$(cd "$(dirname "$0")" && pwd)"
cd "${SITE}"
HUGO="${HUGO:-${SITE}/hugo.sh}"
# go run builds for the host even where go env sets another GOOS/GOARCH.
export GOOS="$(go env GOHOSTOS)" GOARCH="$(go env GOHOSTARCH)"

case "${1:-}" in
  content)
    go run ./tools/content --out content
    ;;
  serve)
    shift
    go run ./tools/content --out content
    exec "${HUGO}" server "$@"
    ;;
  build)
    shift
    go run ./tools/content --out content
    npm ci
    exec "${HUGO}" build --environment production --minify --cleanDestinationDir "$@"
    ;;
  *)
    echo "usage: $0 serve|build|content [hugo flags...]" >&2
    exit 2
    ;;
esac
