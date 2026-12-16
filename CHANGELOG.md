# CHANGELOG


V0.1.0 - 2026-01-06
- Initial release of the project.
-------------------------- 
V0.1.1 - 2026-01-07
- Add sandbox template startupProbe config, fix get instance ip failed when it not ready in sometimes.
-------------------------- 
V0.2.0 - 2026-01-27
- Support E2B Protocol with SDK compatibility.
- Add E2B Code-interpreter support.
- Add E2B Desktop support with VNC and GUI applications.
- Support scale-down by timeout mechanism.
-------------------------- 
V0.3.0 - 2026-03-03
- Add Sandbox template Pool feature, which can pre-create sandbox instances for faster allocation.
- Add dynamic Sandbox template, which can create sandbox instances with template by pattern.
- Add OpenClaw template.
- Fix get default port bug.
- Fix httpServer WriteTimeout config bug.
-------------------------- 
V0.3.1 - 2026-03-12
- Add dynamic templates config load from configmap.
- Template pool support warmup feature, which can pre-run some commands or scripts to keep the sandbox instance warmup and low  resource consumption.
- Add skills for agent use.
-------------------------- 
V0.4.0 - 2026-03-19
- Add UI for sandbox management, which can view sandbox instances, templates, and logs.
-------------------------- 
V0.4.1 - 2026-03-26
- Add sandboxes events and metrics, which can monitor the status and performance of sandbox instances.
- Add template resources config for sandbox instance.
- Add template metadata config, which can customize sandbox-template specific config for different use cases with go-template format, e.g. #5.
- Add UI for sandbox-template config, which can view and edit the sandbox-template(ReplicasSet) config in UI.
--------------------------
V0.4.2 - 2026-04-02
- Add: args field to Template, and update TemplatesConfigPage to support args input #6.
- Add: basic access control to separate system and regular users; system users can manage all sandbox templates and sandbox instances and use configuration features, while regular users can only manage sandbox instances they created. The default system user is: `sys-2492a85b10ed4cb083b2c76b181eac96`.
- Improve: enhance pool acquisition performance by using a local candidate lock to avoid ReplicaSet update conflicts.
- Improve: add sorting for Sandboxes and Pool Sandboxes in UI, with default ordering by creation time.
- Breaking change: remove programmatic label assignment for sandbox-template; configure all labels directly in sandbox-template **update it before upgrade this version** . Reference: [sandbox.yaml](config/sandbox.yaml).
--------------------------
V0.5.0 - 2026-05-19
- Add: capacity management, with support for global capacity limits and per-token capacity limits, including concurrent sandbox creation limits and total sandbox quota limits.
- Add: fast startup mode with no-startupProbe and transport dial retry, enabling fast sandbox startup without using a pool, typically starting a sandbox in about 1-3 seconds.
- Add: idle timeout mechanism, supporting sandbox idle timeout configuration. Sandboxes with no HTTP requests, command exec, files, or other operations are automatically reclaimed, for example: `Sandbox.create(timeout=60*30, metadata={"idleTimeout":"300"})`.
- Add: runtime configuration hot reload, supporting dynamic updates for common configuration items including token config, default template name config, and capacity config.
- Improve: performance optimization by tuning client-go concurrency parameters and replacing API server queries with informers to reduce API server pressure and improve parallel performance. Creating 200 sandboxes with concurrency 50 averages 2.8 seconds.
- Improve: sandbox environment variables, allowing sandbox ID and related information to be accessed from inside the sandbox through environment variables.
- Change: remove unused Template Resources config.
--------------------------
V0.6.0 - 2026-06-03
- Add: Pause/Resume feature, supporting pausing and resuming sandbox instances. When paused, background command snapshots are preserved (e.g., `sbx = Sandbox.create(template="code-sandbox-template", timeout=50*60, lifecycle=SandboxLifecycle(on_timeout="pause", auto_resume=True)); sbx.commands.run("python -m http.server 8001", background=True, timeout=0)`). Upon resume, preserved background command snapshots are automatically re-start.
- Add: UI Dashboard, providing a comprehensive view of sandbox creation status.
- Improve: optimize idle timeout reclamation performance by filtering out sandboxes that don't need reclamation.
--------------------------
V0.7.0 - 2026-06-24
- Add: Sandbox Snapshot feature, which can snapshot the commands started in a sandbox and automatically re-start them on resume.
- Add: Telemetry reporting feature, supporting reporting of sandbox creation, destruction, error, and other log data, making it easier to monitor and analyze sandbox usage.
--------------------------
V0.8.0 - 2026-07-10
- Add: Leader election for the Sandbox Controller to support multi-instance (HA) deployment. Pool replenishment and scaler runs only on the leader, while every replica keeps serving API and proxy traffic. 
- Add: cluster status endpoint (`GET /api/v1/status`) return whole base info.
- Add: Sandbox Snapshot SDK operations, e.g. `sbx.create_snapshot(); sbx.delete_snapshot()`; the snapshot content is returned when fetching sandbox info.
- Change: rename Sandbox-Template to Sandbox-Blueprint to avoid confusion with the Templates concept.
--------------------------
V0.8.1 - 2026-08-05
- Improve: track sandbox last-active time with a per-sandbox Kubernetes Lease instead of Events, reducing kube-apiserver load in the idle-timeout scaler (a single Lease Get instead of listing and scanning Events per sandbox).
- Improve: configure the leader identity via the `LeaderName` environment variable, defaulting to `agent-sandbox-leader`.
- Improve: strengthen sandbox naming robustness by adding a timestamp and user-key prefix.
--------------------------
V0.8.2 - 2026-08-18
- Fix: sandbox creation failure caused by an exception when assigning template metadata onto an empty sandbox metadata.
- Improve: AI Deploy Skill, pin the SDK version and correct external references in the AI Deploy Skill.
- Improve: Templates, WORKDIR environment variable and permission settings in templates.
- Improve: Sandbox List API now supports pagination and metadata filtering (`?limit=100&metadata=workspace%3D<existing>`), #11.
--------------------------
V0.8.3 - 2026-08-20
- Fix: concurrent Resume requests on the same paused sandbox could conflict when updating the ReplicaSet and fail; the loser now detects the conflict and simply waits for the winner's pod instead of erroring.
- Fix: Metrics not showing up in some cases due to a query issue; worked around by redundantly setting `event_name` via `log.String("event_name", tlog.LogName)`, #10.
- Improve: the UI Sandbox list query now supports filtering by Labels (Metadata), #12.
--------------------------
V0.8.4 - 2026-09-01
- Improve: raise the sandbox proxy's response-header timeout from 35s to 5 minutes to fit AI/agent workloads, where time-to-first-byte can be much longer than a typical web backend (long tool-call loops, slow model TTFT under load). This previously surfaced as spurious `net/http: timeout awaiting response headers` errors; only affects the wait for headers, not streaming/SSE response bodies.
- Fix: process snapshot being cleared to empty when fetching processes fails.
- Improve: automated build now injects the version via `-ldflags` instead of a hardcoded version string.
--------------------------
V0.8.5 - 2026-10-20
- Improve: refactor the API handler so that each API path can be configured with its own authentication method.
- Fix: missing authentication on the MCP API; MCP operations now use the real caller identity.
- Improve: upgrade jupyter-server in the sandbox-base-code template to 2.21.0.
--------------------------
V0.8.6 - 2026-10-22
- Fix: API keys and other secrets leaking into logs. Credential headers in the request log (Authorization, Cookie, X-Api-Key, X-Access-Token, etc.), the `api_key` URL parameter, the startup config, the ConfigMap runtime config, sandbox env vars and process snapshots are no longer logged in plain text, #15.
- Fix: experiment features were disabled for all users when `ExperimentTokens` was empty; an empty value now enables them for all users.
- Improve: user keys are now masked to the leading 1/2 instead of 2/3 in logs and endpoints such as `/api/v1/status`.
- Change: the sandbox-create telemetry log message is now plain text instead of JSON, with env vars and process snapshots redacted.
--------------------------
V0.8.7 - 2026-11-17
- Add: sandbox labels for filtering and managing sandboxes; set on create via `metadata={"labels": "team=a"}`, filter on list with label selectors, and update via the `create_snapshot` metadata header. See [proposal/labels.md](proposal/labels.md).
- Add: `MCP_ENABLE` (default `true`) to turn the `/mcp` endpoint on or off.
- Add: envd is initialized with the sandbox access token and env vars on create and resume.
- Add: sandbox reads return `resumeStatus`, `resumedAt` and `resumeReason` in metadata.
- Change: pause no longer captures a process snapshot automatically; create one explicitly via `sbx.create_snapshot()`.
- Change: only the exact configured `SYSTEM_TOKEN` is treated as admin.
- Fix (security): reject control and line-break characters in sandbox create fields to prevent pod spec injection.
- Fix (security): config (templates, blueprint) and pool deletion APIs now require the system token.
- Fix (security): mask user API keys in sandbox, pool, MCP and ratelimit responses.
- Fix (security): enforce sandbox ownership on REST, MCP and E2B APIs; non-owners get 404.
- Fix: intermittent resume failures; resume now waits for envd before restoring processes.
- Improve: snapshot restore is idempotent and skips processes that are already running.
- Improve: E2B API 401 responses use the E2B error format.
--------------------------
V0.8.8 - 2026-11-30
- Fix: requests to sandbox hosts (`{port}-{id}.{domain}`) are proxied to the sandbox for every path; platform routes such as `/api/v1/...`, `/ui/`, `/mcp`, `/e2b/v1/...` and `/healthz` no longer shadow the sandbox's own paths.
- Fix: proxied sandbox requests wait up to 10s for a ready pod as intended; they used to fail with 502 at the first check when the pod was not created, ready or cached yet (e.g. right after create).
- Fix: the router no longer picks a terminated (`Failed`/`Succeeded`) pod, e.g. one rejected at admission or evicted, over the sandbox's running pod; such pods used to cause 502 `no active pod found` (#17).
- Improve: when create or resume times out waiting for the pod, the error includes a short diagnosis (pod phase/reason and recent warning events, e.g. `FailedScheduling`, image pull errors).
- Improve: pause, resume, pod label sync and active lease renew use merge patches instead of full updates, avoiding conflict retries.
- Improve: while a sandbox is resuming, other resumes, E2B `connect` and proxied sandbox requests wait for it to finish and get its result, instead of reaching a pod whose envd is not initialized or whose processes are not restored yet. The scaler pauses a sandbox whose resume never finished (e.g. the controller restarted mid-resume) with pause reason `resume_timeout`.
- Change: envd init is mandatory: create and resume fail when envd does not accept `/init` within 10s, so images must run envd on port `49983`.
- Change: any resume failure (pod not ready, envd init, process snapshot restore) pauses the sandbox again with pause reason `resume_failed`, so the next resume retries from scratch.
- Change: `resumeStatus` in metadata carries `state` (`resuming`/`succeeded`/`failed`) and `envdInitialized`.
- Change: create fails with "template or image is required" when neither is given and both `SANDBOX_DEFAULT_TEMPLATE` and `SANDBOX_DEFAULT_IMAGE` are empty.
--------------------------
V0.8.9 - 2026-12-07
- Feature: E2B `set_timeout` (`POST /e2b/v1/sandboxes/{id}/timeout`): the sandbox times out the given seconds (1..86400) from now; a paused sandbox keeps the new timeout and it counts from the next resume. E2B sandbox info now returns `endAt` (the timeout deadline) instead of a zero time.
- Feature: E2B `GET /e2b/v1/sandboxes/{id}/logs` returns the sandbox container logs as E2B `SandboxLogs` (`logs` and `logEntries` with timestamps). `start` (ms) returns the first `limit` lines from that time; without it the last `limit` lines are returned. `limit` defaults to 1000, max 5000. A sandbox without a pod (e.g. paused) returns empty logs.
- Fix (security): envd access token is a random per-sandbox token instead of the sandbox ID, so knowing a sandbox ID no longer grants envd access. It is stored in sandbox-data, kept across pause/resume, returned only by the E2B API (`envdAccessToken`) and redacted in logs and REST/MCP responses. Sandboxes created before keep using their ID.
- Fix: pool Ready/Size counts only running pool sandboxes, matching the detail rows; creating sandboxes used to be counted as ready. Pools with 0 ready show `0` instead of `-`, and a pool whose template was removed no longer crashes the pool list (#19).
--------------------------
V1.0.0 - 2026-12-16
- Support the E2B lifecycle events API: `GET /e2b/v1/events/sandboxes` and `GET /e2b/v1/events/sandboxes/{sandboxID}` (`offset`, `limit` 1-100 default 10, `orderAsc`, repeatable `types`). Events `created`, `killed` (`kill_reason`, `execution`, `sandbox_metadata`), `updated` (`set_timeout`), `paused` (`pause_mode`), `resumed` (`resume_mode`) and `checkpointed` are recorded as annotated K8s Events on the sandbox ReplicaSet, so every replica reads the same events; retention follows the cluster event TTL (1h by default). The events page now shows `SandboxCreated`/`SandboxKilled`/`SandboxUpdated` (successful deletes were `SandboxDelete`).
- Fix: E2B `connect` and `get` no longer return 409 `is not ready, state: creating`. Create only returns once the sandbox is ready (or fails), so a client connects only to a created sandbox; the 409 came from another controller replica whose cache had not yet seen the sandbox become ready.
- Fix: dynamic template creation with `template.resources, template.metadata` now correctly merges the args into the sandbox's config instead of overwriting it.
--------------------------
