---
status: completed
summary: Added pkg/githubapimetrics counters and wired them through the per-run verdict registry and wrapped process-wide transport, with Ginkgo tests, README and CHANGELOG updates
execution_id: agent-sentry-issue-analyzer-counters-exec-007-github-api-counters
dark-factory-version: v0.201.7
created: "2026-12-22T19:30:00Z"
queued: "2026-12-22T19:24:59Z"
started: "2026-12-22T19:27:01Z"
completed: "2026-12-22T19:34:56Z"
---

<summary>
- The Sentry agent binary now reports its GitHub API calls and rate-limit responses as Prometheus counters
- Both roles (sentry-analyzer-agent, sentry-fix-agent) are distinguishable by their `service` label and by the App id they actually authenticated with
- The analyzer's App-token mint and the fix role's Contents API calls are both counted through the wrapped process-wide transport
- Request buckets are derived from the request path, never from response headers
- Every bounded label combination is pre-initialised to zero and pushed on the existing per-run pushgateway group
- A new optional `CLUSTER` env labels the series (`default: "nuke"`)
</summary>

<objective>
Every GitHub API request the binary makes — both the fix role's Contents API calls and the analyzer's App-token mint — is counted on the existing per-run pushgateway group as `github_api_calls_total` / `github_api_rate_limited_total`, labelled by service, App id, bucket, outcome/class and cluster, so each role's GitHub usage and rate-limit rejections are visible per lane.
</objective>

<context>
Read `README.md`, `docs/dod.md` and the coding guides `go-prometheus-metrics-guide.md`, `go-k8s-binary-conventions.md`, `go-testing-guide.md`, `go-factory-pattern.md`, `go-error-wrapping-guide.md`.

`cmd/run-task/main.go` and `cmd/create-tasks/main.go` build no GitHub client and call no `MintIAT`, so no change is needed there. Requirement 1 below is authoritative if the reference files cannot be fetched inside the container.

Reference implementations to port (do not copy their global-registry registration):
- `github-build-watcher` v0.6.0 `pkg/githubapimetrics.go` — counter definitions, `IsGitHubAPIRequest`, `GitHubAPIBucket`, `IsGitHubRateLimited`.
- `bborbe/github-dark-factory-agent@v0.14.0` `pkg/githubapimetrics.go` — the agent-shaped variant: `NewGitHubAPIRecorder(reg prometheus.Registerer, labels GitHubAPILabels)` registers on a caller-owned registry, plus the `gitHubAPITransport` RoundTripper. That file's `resolveCluster()` reads `os.Getenv("CLUSTER")` — do NOT port that; in this binary `CLUSTER` arrives on the `application` struct.

This binary is a run-once K8s Job with no `/metrics` endpoint. `setupMetrics` (`main.go`) builds two registries:
- `registry` — `agent_job_*` metrics, shared `(agent, task_type)` grouping key, PUT-replaced each run.
- `verdictRegistry` — `agent_job_verdicts_total`, pushed under a per-run grouping key `(agent, task_type, run=<unix>)`; this is the only group where a counter can accumulate across runs. Register the GitHub counters here.

GitHub auth paths in `main.go`:
- `buildClaudeEnv` calls `githubapp.MintIAT(ctx, githubapp.Config{AppID: a.AppID, InstallationID: a.InstallationID, PEM: ...})` when `a.AppID != 0 && a.InstallationID != 0 && a.PEMKey != ""`; the mint is the analyzer role's only GitHub API call.
- `buildGithubClient` builds `githubapp.NewClient(...)` (a `*http.Client`) and wraps it with `newGithubClient`; the fix role's `Repositories.GetContents` / `CreateFile` / `Get` calls go through that client.
- `githubapp.MintIAT` and `githubapp.NewClient` both hand `http.DefaultTransport` to `ghinstallation.New` (`bborbe/maintainer@v0.53.0:githubapp/githubapp.go:59,99`). Wrapping `http.DefaultTransport` before `buildClaudeEnv` runs therefore counts both roles in one place.

`application` struct fields: `Assignee string \`required:"true" arg:"assignee" env:"ASSIGNEE" ...\`` (the deployed lane identity: `sentry-analyzer-agent` / `sentry-fix-agent`), `AppID int64 \`required:"false" arg:"app-id" env:"APP_ID" ...\`` (the runtime App id), `PushgatewayURL`, `TaskType`. There is no `Cluster` field yet.

`main_test.go` is a Ginkgo v2 suite in `package main`. `pkg/metrics` has `metrics.go`, `metrics_suite_test.go`, `metrics_test.go` — follow that package shape for the new package.
</context>

<requirements>
1. Add package `pkg/githubapimetrics` (files `pkg/githubapimetrics/githubapimetrics.go`, `githubapimetrics_suite_test.go`, `githubapimetrics_test.go`), ported from `bborbe/github-dark-factory-agent@v0.14.0/pkg/githubapimetrics.go`:
   - Constants: `GitHubAPIBucketCore = "core"`, `GitHubAPIBucketSearch = "search"`, `GitHubAPIBucketGraphQL = "graphql"`, `GitHubAPIClassUnclassified = "unclassified"`.
   - `type GitHubAPILabels struct { Service, Credential, Cluster string }`.
   - `type GitHubAPIRecorder interface { Record(req *http.Request, resp *http.Response, err error) }` with `//go:generate go run github.com/maxbrunsfeld/counterfeiter/v6@v6.12.2 -o mocks/github_api_recorder.go --fake-name GitHubAPIRecorder . GitHubAPIRecorder` (run the generator; leave `pkg/githubapimetrics/mocks/github_api_recorder.go` in the working tree — do NOT git-commit, per `<constraints>`).
   - `func NewGitHubAPIRecorder(reg prometheus.Registerer, labels GitHubAPILabels) GitHubAPIRecorder`: defines `github_api_calls_total{service,credential,bucket,outcome,cluster}` and `github_api_rate_limited_total{service,credential,bucket,class,cluster}`, calls `reg.MustRegister(...)`, then pre-initialises EVERY bounded combination with `.Add(0)` (3 buckets × 2 outcomes for calls; 3 buckets × 1 class for rate-limited). Do not read `os.Getenv` here.
   - `Record`: no-op unless `IsGitHubAPIRequest(req)`; bucket from `GitHubAPIBucket(req)` (request path only — never read `X-RateLimit-*` for bucket); outcome `error` when `err != nil || resp == nil || resp.StatusCode >= 400`, else `success`; increment calls; when `err == nil && IsGitHubRateLimited(resp)` increment rate-limited with `class="unclassified"`.
   - `IsGitHubAPIRequest`, `GitHubAPIBucket`, `IsGitHubRateLimited` ported verbatim in behaviour (`IsGitHubAPIRequest` accepts `api.github.com`, `localhost`, `127.0.0.1`, `::1`, plus `/api/v3/` and `/api/graphql` paths so `httptest` stubs exercise the same path).
   - `func NewGitHubAPITransport(inner http.RoundTripper, recorder GitHubAPIRecorder) http.RoundTripper`: returns `inner` unchanged when `recorder == nil`; falls back to `http.DefaultTransport` when `inner == nil`; `RoundTrip` calls `inner.RoundTrip(req)` then `recorder.Record(req, resp, err)`.
2. In `main.go`:
   - Add to `application`: `Cluster string \`required:"false" arg:"cluster" env:"CLUSTER" usage:"Cluster name stamped as the cluster label on github_api_* counters" default:"nuke"\``.
   - Add a method `func (a *application) newGitHubAPIRecorder(registry prometheus.Registerer) githubapimetrics.GitHubAPIRecorder` returning `githubapimetrics.NewGitHubAPIRecorder(registry, githubapimetrics.GitHubAPILabels{Service: a.Assignee, Credential: strconv.FormatInt(a.AppID, 10), Cluster: a.Cluster})`. (This is the seam the two-App-id test drives; `strconv` is already imported in `main.go`.)
   - Change `setupMetrics` to create the recorder on `verdictRegistry` by calling `a.newGitHubAPIRecorder(verdictRegistry)` and return it: `(libmetrics.JobMetrics, metrics.Metrics, githubapimetrics.GitHubAPIRecorder, func())`. Keep the existing two pushers and grouping keys unchanged. Calling the method (not constructing the recorder inline) is what makes the two-App-id test cover the production wiring.
   - In `Run`, immediately after `setupMetrics` and before `buildClaudeEnv`/`buildGithubClient`, wrap the process-wide transport: `http.DefaultTransport = githubapimetrics.NewGitHubAPITransport(http.DefaultTransport, githubAPIRecorder)`. (`Run` is at 49/50 funlen statements — this one assignment is the entire budget; do not add another statement to `Run`.)
3. Tests (Ginkgo v2 / Gomega only; no stdlib table tests, no `testing.T` outside suite entry):
   - `pkg/githubapimetrics/githubapimetrics_test.go` (`package githubapimetrics_test`) using a fresh `prometheus.NewRegistry()` and `registry.Gather()`:
     - pre-init: after `NewGitHubAPIRecorder(reg, labels)` every bounded combination exists at 0 (6 `github_api_calls_total` series, 3 `github_api_rate_limited_total` series).
     - bucket from path, never from the response header: record a search request (`https://api.github.com/search/issues`) whose response carries `X-RateLimit-Resource: core` → `bucket="search"` count 1 and `bucket="core"` count 0; then a core request (`https://api.github.com/repos/o/r`) and a search request again → `bucket="search"` count 2, `bucket="core"` count 1. Use full `https://api.github.com/...` URLs for direct `Record` calls — `Record` no-ops on a host `IsGitHubAPIRequest` rejects (a bare `httptest.NewRequest("/search/issues", nil)` has host `example.com`).
     - 429 fixture through `NewGitHubAPITransport` with an `httptest.NewServer` returning 429 → `github_api_calls_total{outcome="error"}` increments by 1 and `github_api_rate_limited_total{class="unclassified"}` increments by 1.
     - transport path: assign `http.DefaultTransport = NewGitHubAPITransport(http.DefaultTransport, recorder)` (restore the original with `DeferCleanup`), send a request to an `httptest` stub through it, and assert `github_api_calls_total` increments by 1; a request whose URL host is `sentry.io` (inner transport stub returning 200) increments nothing.
     - branch coverage: 403 with `X-RateLimit-Remaining: 0` and 403 with `Retry-After` each count rate-limited; 403 with remaining `4999` does not; `GitHubAPIBucket` returns `graphql` for `/graphql` and `/api/graphql`, and `search` for `/api/v3/search/issues`; nil `req`/`resp` guards are safe (`IsGitHubAPIRequest(nil)` false, `IsGitHubRateLimited(nil)` false, `GitHubAPIBucket(nil)` `core`); `NewGitHubAPITransport(inner, nil)` returns `inner` unchanged and `NewGitHubAPITransport(nil, rec)` falls back to `http.DefaultTransport`. Target ≥80% statement coverage for the new package.
   - `main_test.go`: two-App-id test — construct `&application{Assignee: "sentry-fix-agent", AppID: 4931537, Cluster: "nuke-prod"}` and `&application{Assignee: "sentry-analyzer-agent", AppID: 4710998, Cluster: "nuke-prod"}`, call `newGitHubAPIRecorder` on a fresh registry for each, drive one GitHub request through the recorder (or wrapped transport), gather, and assert the emitted `credential` label is `4931537` and `4710998` respectively and `service`/`cluster` match the config.
   - `pkg/githubapimetrics/githubapimetrics_test.go`: label-hygiene test — with a fresh registry and a `GitHubAPILabels{Service: "sentry-fix-agent", Credential: "4931537", Cluster: "nuke-prod"}` recorder, record one request and gather; assert every emitted label name is one of `service`, `credential`, `bucket`, `outcome`, `class`, `cluster`, every `credential` value matches `^([0-9]+|pat|anonymous)$`, every `bucket`/`outcome`/`class` value is one of the bounded constants, and no label value matches `BEGIN .*PRIVATE KEY` or `gh[ps]_[A-Za-z0-9]{20,}`.
   - `main_test.go`: `CLUSTER` env/default contract test — drive `&application{}` through the argument framework, not a struct literal: call `argument.ParseEnv(ctx, app, []string{"CLUSTER=nuke-prod"})` and assert `app.Cluster == "nuke-prod"`; then apply `argument.DefaultValues(ctx, app)` via `argument.Fill(ctx, app, defaults)` and assert `app.Cluster == "nuke"`. The struct literal above never touches the `env:"CLUSTER"` / `default:"nuke"` tags, so a tag typo would silently mislabel every series. (`github.com/bborbe/argument/v2` is currently indirect in go.mod; `go mod tidy` promotes it to direct.)
4. Update `README.md`'s Configuration table with the new optional `CLUSTER` env var (default `nuke`) and add a `## Unreleased` bullet to `CHANGELOG.md` describing the new counters. `CHANGELOG.md` has no `## Unreleased` section today (newest heading is `## v0.31.4`): create `## Unreleased` directly above it.
5. Self-check: before finishing, re-run `<verification>` and confirm it passes; walk each requirement above against the change.
</requirements>

<constraints>
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
- No `os.Getenv` in `pkg/githubapimetrics`; `CLUSTER`, `ASSIGNEE` and `APP_ID` are read by the `application` struct tags in `main.go` only.
- Errors via `github.com/bborbe/errors` (no `fmt.Errorf`, no bare `return err`); exported symbols have GoDoc comments; BSD license header on every new file.
- Do not change the existing `agent_job_*` registry or its grouping key; the new counters go on `verdictRegistry` (per-run grouping key).
- Do not add a `/metrics` HTTP endpoint.
- No AI attribution in code or docs.
</constraints>

<verification>
Run `ROOTDIR=/workspace make precommit` -- must pass.
</verification>
