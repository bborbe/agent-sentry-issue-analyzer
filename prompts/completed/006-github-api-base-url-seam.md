---
status: completed
summary: Added a GITHUB_API_BASE_URL override so the go-github client and its retry host list derive from one configurable base, with unset behaviour unchanged; all seven requirements met (env var deliberately not added to example.env/dev.env/prod.env/common.env since it is unset in normal operation, and the scenario criterion does not apply because this is a stub-server test override, not a product integration seam).
execution_id: agent-sentry-issue-analyzer-seam-exec-006-github-api-base-url-seam
dark-factory-version: v0.198.17
created: "2026-11-29T21:40:00Z"
queued: "2026-11-29T23:05:47Z"
started: "2026-11-29T23:08:10Z"
completed: "2026-11-29T23:18:00Z"
---

<summary>
- The go-github client this agent builds now reads its API base from GITHUB_API_BASE_URL
- Unset, behaviour is unchanged — the variable is purely additive
- The retry layer and the client read the same value, so they cannot disagree
- A test probe can point the client at a stub server without changing what the agent does when the variable is unset
- No client timeout is added; the retry budget is unchanged
</summary>

<objective>
Make the go-github client's API base configurable through `GITHUB_API_BASE_URL`, so a rate-limit probe can redirect the agent at a stub server without changing what it does when the variable is unset.
</objective>

<context>
Read `README.md` for the agent's shape and `docs/fix-lane.md` for the GitHub write lane. The coding conventions that apply here are `go-factory-pattern.md`, `go-composition.md` and `go-testing-guide.md`.

**The consumer of this seam** is the rate-limit probe recorded on the Obsidian task page *Make the Seven Client-Bearing GitHub Agents Back Off and Retry Instead of Stopping* (its SC2 and the `GITHUB_API_BASE_URL` subtask). This binary is the only one of the five whose client is a **go-github** client rather than a bare `*http.Client`, so its seam is a construction option, not a base string.

`main.go` builds the client in `buildGithubClient` (~line 423):

- `githubapp.NewClient(ctx, githubapp.Config{...})` returns an App-authenticated `*http.Client` with **no `Timeout`**.
- `appHTTPClient = wrapRetryTransport(appHTTPClient, []string{"api.github.com"})` (~line 435) wraps its transport with `bborbe/http`'s rate-limit retry round tripper, hardcoding the host list.
- `github.NewClient(github.WithHTTPClient(appHTTPClient))` (~line 436) builds the go-github client against the library's default base.

`wrapRetryTransport` (~line 401) takes the host list explicitly precisely so a test can point it at a stub. It nil-guards `client.Transport` before wrapping.

**⚠️ go-github v88's base URL is not a settable field.** In `github.com/google/go-github/v88 v88.0.0`, `Client.baseURL` is **unexported** (`github.go:176`; line 353 is `clientOptions.baseURL`) and `Client.BaseURL()` is a **method** returning a string (`github.go:693`). The only way to set it is the construction option `github.WithURLs(baseURL, uploadURL *string)` (`github.go:444`) — which is what this repo's own tests already use (`pkg/steps/fix_test.go:40`, `pkg/fixagent/writer_test.go:36`, `pkg/factory/fix_wiring_test.go:113`). Assigning `client.BaseURL = ...` does not compile.

`os` and `strings` are already imported in `main.go`; `net/url` is not.

`cmd/run-task/main.go` builds no GitHub client (verified), so no change is needed there.

**Deliberately out of scope:** the startup IAT mint inside `githubapp.NewClient` — a stub cannot mint an installation token, so redirecting the mint would fail the agent before it reached the retry layer. That is also why `buildGithubClient` cannot itself be driven in a test (it early-returns on empty App credentials); the seam is tested through the helper it calls.
</context>

<requirements>
1. In `main.go`, add (and add `net/url` to the imports):

   ```go
   // defaultGithubAPIBase is the production GitHub REST API base.
   const defaultGithubAPIBase = "https://api.github.com"

   // githubAPIBaseFromEnv returns the GitHub API base, overridable by
   // GITHUB_API_BASE_URL. Unset, it is defaultGithubAPIBase and behaviour is
   // unchanged. At most one trailing slash is stripped here; the constructor
   // collapses any remainder to exactly one.
   //
   // The override exists so a controlled rate-limit probe can reach a stub as
   // http://api.github.com:8080/, keeping the api.github.com hostname while
   // carrying plain HTTP to a stub.
   func githubAPIBaseFromEnv() string {
       if v := strings.TrimSpace(os.Getenv("GITHUB_API_BASE_URL")); v != "" {
           return strings.TrimSuffix(v, "/")
       }
       return defaultGithubAPIBase
   }

   // retryHostsFor returns the hosts the retry round tripper matches: always
   // api.github.com, plus the override's host when it differs, so a probe
   // pointed at a stub on another host still retries.
   func retryHostsFor(apiBase string) []string {
       hosts := []string{"api.github.com"}
       if u, err := url.Parse(apiBase); err == nil && u.Hostname() != "" &&
           u.Hostname() != "api.github.com" {
           hosts = append(hosts, u.Hostname())
       }
       return hosts
   }

   // newGithubClient builds the go-github client against apiBase. go-github's
   // parseURL appends the trailing "/" its request builder requires, so the
   // base is collapsed to exactly one here — a double slash would otherwise
   // survive into every request path as "//repos/...". A separate function
   // lets a test point it at a stub without App credentials.
   func newGithubClient(httpClient *http.Client, apiBase string) (*github.Client, error) {
       base := strings.TrimRight(apiBase, "/") + "/"
       return github.NewClient(
           github.WithHTTPClient(httpClient),
           github.WithURLs(&base, nil),
       )
   }
   ```

2. Change `buildGithubClient` to read the base **once** and use that one value for both the retry host list and the go-github base, so they cannot disagree:

   ```go
   apiBase := githubAPIBaseFromEnv()
   appHTTPClient = wrapRetryTransport(appHTTPClient, retryHostsFor(apiBase))
   githubClient, err := newGithubClient(appHTTPClient, apiBase)
   if err != nil {
       return nil, errors.Wrap(ctx, err, "create github client")
   }
   return githubClient, nil
   ```

   **Keep the existing error wrap** — `buildGithubClient` already wraps this call with `errors.Wrap(ctx, err, "create github client")`, and dropping it would violate `go-error-wrapping-guide.md` and constraint 3.

   **The trailing slash is load-bearing:** go-github's request builder rejects a base whose path does not end in `/` (`github.go:782`), and `parseURL` appends one when it is missing — so `newGithubClient` collapses the base to exactly one trailing slash, and a double slash would survive into every request path. Set the base only through `github.WithURLs` at construction: `WithHTTPClient` alone leaves the library's default base in place, and `Client.BaseURL` is a **method**, not an assignable field.

3. Do **not** change `wrapRetryTransport`'s signature or its nil-`Transport` guard, the client `Timeout` policy (there is none — `githubapp.NewClient` sets no `Timeout`, so do not add one), request building, error wording, or any other function's signature.

4. Add tests. `main_test.go` already exists with a `Describe("buildGithubClient")` block; **add sibling `Describe` blocks** for `newGithubClient`, `githubAPIBaseFromEnv` and `retryHostsFor` — the repo's convention is one top-level `Describe` per function. Add the `github.com/google/go-github/v88/github` import to `main_test.go` if it is not already there. Use `GinkgoT().Setenv`. Cover:
   a. **Production construction reaches the stub.** Call `newGithubClient(srv.Client(), srv.URL)` — the exact function `buildGithubClient` calls — and issue one read through the returned client (e.g. `Repositories.Get`), asserting the stub received the request at the expected path. `buildGithubClient` itself cannot run without App credentials (`githubapp.NewClient` mints an installation token and the function early-returns when they are empty), so `newGithubClient` is the production path under test. Do not fabricate App credentials.
   b. **Trailing slash collapse.** With the stub URL **plus a doubled trailing slash** (`srv.URL + "//"`) passed as `apiBase`, assert the request path is `/repos/...`, not `//repos/...`. A single trailing slash passes with or without the collapse, so it does not discriminate. Use a bare `http.HandlerFunc`, not `http.ServeMux` — a mux would clean the path and hide a regression.
   c. **Env override and unset defaults.** With `GinkgoT().Setenv("GITHUB_API_BASE_URL", "")`, assert `githubAPIBaseFromEnv()` returns `https://api.github.com` and `retryHostsFor("https://api.github.com")` returns exactly `[]string{"api.github.com"}`. Then `GinkgoT().Setenv("GITHUB_API_BASE_URL", srv.URL+"/")` and assert `githubAPIBaseFromEnv()` returns `srv.URL` (trailing slash trimmed), that a whitespace-padded value (`"  "+srv.URL+"  "`) also returns `srv.URL`, and one read through `newGithubClient(srv.Client(), githubAPIBaseFromEnv())` reaches the stub — this is the only test that executes the env read, without which the variable's set-branch and its trim are dead code.
   d. **Hosts derive from the override, and the retry layer matches them.** Assert `retryHostsFor("http://api.github.com:8080")` returns exactly `[]string{"api.github.com"}` — the hostname is what `RetryHosts` matches, so the port is stripped and the host is already covered. Also assert `retryHostsFor("http://127.0.0.1:9999")` returns `[]string{"api.github.com", "127.0.0.1"}`, so the override branch is exercised, and that `retryHostsFor("not a url")` returns exactly `[]string{"api.github.com"}` (the parse-failure branch). **Then prove the boundary:** start a stub whose handler returns `429` with `Retry-After: 1` once and `200` after, wrap it with `wrapRetryTransport(srv.Client(), retryHostsFor(srv.URL))`, build the client with `newGithubClient(wrapped, srv.URL)`, issue one read, and assert the handler saw **two** requests. `RetryHosts` matches `req.URL.Hostname()`, so a port-carrying host would silently stop retrying — the constant-value assertions above cannot catch that, and this is the only test that drives the new value through `libhttp` as production does.

   Match the surrounding Ginkgo v2 / Gomega style.

5. Update `CHANGELOG.md` with one `## Unreleased` bullet describing the seam and stating that unset behaviour is unchanged. If no `## Unreleased` section exists, create one directly above the newest released `## vX.Y.Z` heading; do not rename or renumber any released heading.

6. Document `GITHUB_API_BASE_URL` in `README.md`: add a short "Configuration" section (README has none today) with one row naming the variable, its default `https://api.github.com`, and that it exists only for rate-limit probes and is unset in normal operation. **Do not add it to `example.env`, `dev.env`, `prod.env` or `common.env`** — those are build/deploy inputs, not runtime agent config, and the variable is unset in normal operation. State that decision in the completion report so the `docs/dod.md` "examples updated" criterion is answered rather than skipped.

7. Before finishing, re-run `<verification>` and confirm it passes; then walk each numbered requirement against the change and report any that is unmet.
</requirements>

<constraints>
- Do NOT commit — dark-factory handles git
- Existing tests must pass unchanged — that is the additive-behaviour evidence
- Allowed files: `main.go`, `main_test.go`, `CHANGELOG.md`, `README.md`
- Do not touch `cmd/run-task/main.go`, the `githubapp` package (`github.com/bborbe/maintainer/githubapp`), or any other package
- Do not add a dependency — `net/url`, `os` and `strings` are stdlib
- Do not add a `Timeout` to the App client
- This seam is a stub-server test override, not a product integration seam; `docs/dod.md`'s "integration seam → scenario" criterion does not apply — say so explicitly in the completion report
</constraints>

<verification>
Run `ROOTDIR=/workspace make precommit` -- must pass.
</verification>
