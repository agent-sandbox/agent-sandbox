# Agent Sandbox UI

Web console for Agent Sandbox v2. Two views, two credentials:

| View | Route | Credential | Header |
|---|---|---|---|
| Administrator | `/ui/#/admin/*` | ApiServer internal token | `X-Agent-Sandbox-Token` |
| User | `/ui/#/user/*` (placeholder) | The user's own API key | `X-API-Key` |

The administrator view reads the [admin API](../docs/05-api.md#5-admin-api-apiserver): overview, workers by pool (state, allocation, usage, cached images, recent scaling actions), every sandbox of every key (filter, inspect, force delete), and the running configuration (read-only).

Stack: React, TypeScript, Vite, Tailwind CSS 4 with DaisyUI 5, TanStack Query, React Router (hash routing, so it works under any mount prefix).

## Develop

```bash
npm install
VITE_PROXY_TARGET=http://<apiserver-or-ingress> npm run dev   # default http://127.0.0.1:10000
```

The dev server proxies `/admin`, `/api` and `/healthz` to `VITE_PROXY_TARGET`.

## Build

```bash
npm run build    # output in dist/, relative asset paths
npm run lint     # type check
```

The ApiServer serves `dist/` at `/ui/` (in the image: `/ui/dist`, see [05 §5.4](../docs/05-api.md#54-web-console)). `make ui` at the repository root builds it (`NPM_REGISTRY=...` for a mirror); `make images` runs it.

## Security note

Credentials are kept in `localStorage` for now (`as.admin.token`, `as.user.key`). A safer scheme (server-issued HttpOnly session cookie) is planned; until then, open the UI only from trusted browsers.
