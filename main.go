// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command agent-sentry-issue-analyzer is the canonical AI-heavy agent: one Claude
// invocation per phase, all logic in the prompt + allowed tools.
//
// This binary is the Kafka entry point — spawned as a K8s Job by
// task/executor with TASK_CONTENT + TASK_ID + PHASE + KAFKA_BROKERS env.
// For local CLI mode (file-based), see cmd/run-task/main.go.
//
// Reference implementation for AI-heavy agents using the agent framework
// (lib.NewAgent + claude.NewAgentStep). Other agents (trade-analysis,
// pr-reviewer) follow the same shape — copy this main.go and swap
// prompts/tools.
package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	agentlib "github.com/bborbe/agent"
	claudelib "github.com/bborbe/agent/claude"
	delivery "github.com/bborbe/agent/delivery"
	"github.com/bborbe/agent/envparse"
	libmetrics "github.com/bborbe/agent/metrics"
	"github.com/bborbe/cqrs/base"
	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	libkafka "github.com/bborbe/kafka"
	"github.com/bborbe/maintainer/githubapp"
	libsentry "github.com/bborbe/sentry"
	"github.com/bborbe/service"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault/pkg/domain"
	"github.com/golang/glog"
	"github.com/google/go-github/v88/github"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/push"

	"github.com/bborbe/agent-sentry-issue-analyzer/pkg/factory"
	"github.com/bborbe/agent-sentry-issue-analyzer/pkg/githubapimetrics"
	"github.com/bborbe/agent-sentry-issue-analyzer/pkg/metrics"
	"github.com/bborbe/agent-sentry-issue-analyzer/pkg/preflight"
)

// agentName is the identity string used for Prometheus metric grouping and logging.
const agentName = "claude-agent"

// taskTypeSentryCollector is the collector step's task-type literal (mirrors
// factory.taskTypeSentryCollector). The collector has a single planning phase and
// a different tool contract (scripts/sentry-create-tasks.sh instead of
// sentry-read.sh / repo-clone.sh), so it gets its own preflight.
const taskTypeSentryCollector = "sentry-collector"

// taskTypeSentryFix is the fix step's task-type literal (mirrors
// factory.taskTypeSentryFix). The fix agent has a single planning phase and a
// tool contract that needs only the read-only repo-clone tool (it files specs
// through the GitHub API, not Bash), so it gets its own preflight.
const taskTypeSentryFix = "sentry-fix"

func main() {
	app := &application{}
	os.Exit(service.Main(context.Background(), app, &app.SentryDSN, &app.SentryProxy))
}

type application struct {
	SentryDSN      string `required:"false" arg:"sentry-dsn"       env:"SENTRY_DSN"       usage:"SentryDSN"                                        display:"length"`
	SentryProxy    string `required:"false" arg:"sentry-proxy"     env:"SENTRY_PROXY"     usage:"Sentry Proxy"                                     display:"length"`
	SentryAPIToken string `required:"true"  arg:"sentry-api-token" env:"SENTRY_API_TOKEN" usage:"Sentry REST API Bearer token (teamvault-sourced)" display:"length"`

	// The Sentry org and base URL this run reads. Both have baked bborbe
	// defaults, so an unset value silently reads the wrong org instead of
	// failing — a Seibert-lane token then answers 403 on the script path and
	// 404 on the identity path. They reach two consumers: the Claude
	// subprocess env, and every Sentry resolver/trace reader the provider
	// builds. The collector's Config CR sets both; a lane that sets neither
	// keeps the personal defaults, and a lane that sets exactly one is refused
	// at startup (see validateSentryConfig) rather than silently pairing one
	// lane's URL with another lane's org.
	SentryURL string `required:"false" arg:"sentry-url" env:"SENTRY_URL" usage:"Sentry base URL, e.g. https://seibert-group.sentry.io"`
	SentryOrg string `required:"false" arg:"sentry-org" env:"SENTRY_ORG" usage:"Sentry organization slug, e.g. seibert-group"`

	// Atlassian credentials for the BRO Jira read (scripts/jira-read.sh), which
	// answers the Jira half of the `already-tracked` verdict. Sourced like
	// SENTRY_API_TOKEN: teamvault-rendered into the pod env and granted through
	// the agent Config CRD. JiraCloudID is the API-gateway path segment — a
	// scoped token sent to the site URL answers 401, so the gateway is the only
	// supported shape.
	JiraCloudID  string `required:"false" arg:"jira-cloud-id"  env:"JIRA_CLOUD_ID"  usage:"Atlassian cloud id for the API gateway"`
	JiraEmail    string `required:"false" arg:"jira-email"     env:"JIRA_EMAIL"     usage:"Jira account email for Basic auth"`
	JiraAPIToken string `required:"false" arg:"jira-api-token" env:"JIRA_API_TOKEN" usage:"Jira API token (teamvault-sourced)"     display:"length"`

	// Assignee is this agent's own identity — the exact value agent-task-executor
	// matches against the Config CR's spec.assignee. Required, deliberately with
	// no default: the lane's env: block in nuke agent/values-{dev,prod}.yaml is
	// the single source, so a rename is a config diff rather than a code change
	// plus rebuild. An unset value fails loudly at startup instead of stamping an
	// empty assignee onto a reassigned task, which the executor would silently
	// drop (skipped_unknown_assignee) — task filed, nothing claims it, no error.
	Assignee string `required:"true" arg:"assignee" env:"ASSIGNEE" usage:"This agent's Config CR assignee (the executor's dispatch key)"`

	// git-rest endpoint for the target vault. The collector step observes how
	// many per-alert task files actually landed through it (scripts/vault-list.sh),
	// because the controller owns dedup — published != landed.
	GitRestURL string `required:"false" arg:"git-rest-url" env:"GIT_REST_URL" usage:"git-rest HTTP endpoint for the target vault, e.g. http://vault-obsidian-personal:9090"`

	// The typed vault API, which now answers "which alerts are already tracked"
	// (scripts/vault-list.sh). Separate from GitRestURL because it is a different
	// service on a different host: the listing asks what a task IS, not where its
	// file sits, so a vault renumbering cannot break it.
	VaultAPIURL string `required:"false" arg:"vault-api-url" env:"VAULT_API_URL" usage:"typed vault API endpoint, e.g. http://vault-api-personal:9090"`

	// Optional git-rest gateway shared secret, forwarded to the subprocess when set.
	GatewaySecret string `required:"false" arg:"gateway-secret" env:"GATEWAY_SECRET" usage:"git-rest gateway shared secret" display:"length"`

	// GitHub App auth for read-only cloning of private repos (repo-clone.sh).
	// The pod mints an installation access token at startup (same pattern as
	// github-pr-review-agent resolveAuth) and exposes it to the Claude
	// subprocess as GIT_CLONE_TOKEN so repo-clone.sh can clone private
	// bborbe/seibert repos. APP_ID + INSTALLATION_ID + one of PEM/PEM_KEY are
	// required for App auth.
	AppID          int64  `required:"false" arg:"app-id"          env:"APP_ID"          usage:"GitHub App ID (numeric); required for App auth"`
	InstallationID int64  `required:"false" arg:"installation-id" env:"INSTALLATION_ID" usage:"GitHub App installation ID; required for App auth"`
	PEMKey         string `required:"false" arg:"pem-key"         env:"PEM_KEY"         usage:"GitHub App private key (PEM) as env var content"   display:"length"`

	// RepoAllowlist bounds which repositories the fix agent may file specs into
	// (comma-separated owner/name list, e.g. "bborbe/trading,bborbe/kafka").
	// Empty means no allowlist bound — the App installation scope remains the hard wall.
	RepoAllowlist string `required:"false" arg:"repo-allowlist" env:"REPO_ALLOWLIST" usage:"Comma-separated repo allowlist for the sentry-fix agent"`

	// Claude Code CLI configuration
	ClaudeConfigDir claudelib.ClaudeConfigDir `required:"false" arg:"claude-config-dir" env:"CLAUDE_CONFIG_DIR" usage:"Claude Code config directory"`

	// Agent directory (contains .claude/ with CLAUDE.md and commands)
	AgentDir claudelib.AgentDir `required:"false" arg:"agent-dir" env:"AGENT_DIR" usage:"Agent directory with .claude/ config" default:"agent"`

	// Allowed tools (comma-separated)
	AllowedToolsRaw string `required:"false" arg:"allowed-tools" env:"ALLOWED_TOOLS" usage:"Comma-separated list of allowed tools"`

	// Task content from agent pipeline
	TaskContent string `required:"true" arg:"task-content" env:"TASK_CONTENT" usage:"Raw task markdown from vault"`

	// Environment context passed to prompt (comma-separated KEY=VALUE pairs)
	EnvContextRaw string `required:"false" arg:"env-context" env:"ENV_CONTEXT" usage:"Comma-separated KEY=VALUE pairs for prompt context"`

	// Environment variables passed to Claude CLI process (comma-separated KEY=VALUE pairs).
	// Use this for ad-hoc / less-common env vars. The three load-bearing Anthropic provider
	// vars below have dedicated arg slots so they don't have to be packed into this string.
	ClaudeEnvRaw string `required:"false" arg:"claude-env" env:"CLAUDE_ENV" usage:"Comma-separated KEY=VALUE pairs for Claude CLI environment"`

	// Anthropic-compatible provider routing. Setting AnthropicBaseURL + AnthropicAuthToken
	// routes the claude CLI to an alt-provider (e.g. MiniMax via https://api.minimax.io/anthropic).
	// AnthropicModel drives both the `--model` CLI flag and the ANTHROPIC_MODEL env var seen by
	// the claude subprocess. Non-empty values override the same keys in ClaudeEnvRaw.
	AnthropicBaseURL   string                `required:"false" arg:"anthropic-base-url"   env:"ANTHROPIC_BASE_URL"   usage:"Anthropic-compatible API base URL"`
	AnthropicAuthToken string                `required:"false" arg:"anthropic-auth-token" env:"ANTHROPIC_AUTH_TOKEN" usage:"Bearer token for ANTHROPIC_BASE_URL"                                  display:"length"`
	AnthropicModel     claudelib.ClaudeModel `required:"false" arg:"anthropic-model"      env:"ANTHROPIC_MODEL"      usage:"Model name; also exposed to the claude subprocess as ANTHROPIC_MODEL"                  default:"sonnet"`

	// Branch for Kafka result delivery
	Branch base.Branch `required:"false" arg:"branch" env:"BRANCH" usage:"branch"`

	// Explicit Kafka topic prefix (independent of Branch; empty means unprefixed topics)
	TopicPrefix base.TopicPrefix `required:"false" arg:"topic-prefix" env:"TOPIC_PREFIX" usage:"Explicit Kafka topic prefix; empty means unprefixed topics"`

	// Stage is the deployment stage (dev|prod), forwarded to the collector script
	// as STAGE so scripts/sentry-create-tasks.sh can pass --stage to
	// /create-tasks. Empty means the collector script's default (dev).
	Stage string `required:"false" arg:"stage" env:"STAGE" usage:"Deployment stage (dev|prod); forwarded to the collector script"`

	// TargetVault is the Obsidian vault slug the collector's /create-tasks
	// publishes per-alert tasks into (e.g. "personal"), forwarded to the
	// collector script as TARGET_VAULT.
	TargetVault string `required:"false" arg:"target-vault" env:"TARGET_VAULT" usage:"Obsidian vault slug for collector-published per-alert tasks"`

	// Phase to run (framework requires explicit phase)
	Phase domain.TaskPhase `required:"false" arg:"phase" env:"PHASE" usage:"Agent phase: planning | execution | ai_review" default:"execution"`

	// Kafka delivery (optional — only active when TASK_ID is set)
	KafkaBrokers libkafka.Brokers        `required:"false" arg:"kafka-brokers" env:"KAFKA_BROKERS" usage:"Comma separated list of Kafka brokers"`
	TaskID       agentlib.TaskIdentifier `required:"false" arg:"task-id"       env:"TASK_ID"       usage:"Agent task identifier for publishing results back to task controller"`

	PushgatewayURL string `required:"false" arg:"pushgateway-url" env:"PUSHGATEWAY_URL" usage:"Prometheus PushGateway URL"                                         default:"http://pushgateway:9090"`
	TaskType       string `required:"false" arg:"task-type"       env:"TASK_TYPE"       usage:"Task type label for metric grouping"                                default:"unknown"`
	Cluster        string `required:"false" arg:"cluster"         env:"CLUSTER"         usage:"Cluster name stamped as the cluster label on github_api_* counters" default:"nuke"`

	// Build identity. Baked into the image at build time (Dockerfile ARG -> ENV,
	// fed by Makefile.docker build-args) and printed unconditionally at startup
	// by the argument framework — no verbosity flag needed.
	//
	// This is the deploy-freshness signal. The agents run from the mutable tags
	// :dev/:prod, so neither the tag nor the image digest answers "which commit
	// is this Job pod actually running?". These are Jobs, not Deployments: the
	// pod exists only for the duration of one task, so there is no long-lived
	// pod to inspect between runs. The startup log line is the only per-run
	// provenance that survives the pod.
	//
	// Deliberately string, not libtime.DateTime: the Dockerfile defaults
	// BUILD_DATE to "unknown", and the argument framework treats an
	// unmarshal failure as fatal — a typed field would refuse to start the
	// agent rather than report an unknown build date.
	BuildGitVersion string `required:"false" arg:"build-git-version" env:"BUILD_GIT_VERSION" usage:"Build Git version (git describe)" default:"dev"`
	BuildGitCommit  string `required:"false" arg:"build-git-commit"  env:"BUILD_GIT_COMMIT"  usage:"Build Git commit hash"            default:"none"`
	BuildDate       string `required:"false" arg:"build-date"        env:"BUILD_DATE"        usage:"Build timestamp (RFC3339)"        default:"unknown"`
}

// createDeliverer builds the Kafka-or-Noop result deliverer. Empty taskID
// means "no Kafka" — returns a noop deliverer and an empty cleanup. Non-empty
// taskID requires non-empty brokers; the cleanup closes the SyncProducer.
// Boot-time decision, kept in main.go (per go-factory-pattern: factories
// compose, main.go interprets config + owns lifecycle).
func (a *application) createDeliverer(
	ctx context.Context,
) (agentlib.ResultDeliverer, func(), error) {
	if a.TaskID == "" {
		return delivery.NewNoopResultDeliverer(), func() {}, nil
	}
	if len(a.KafkaBrokers) == 0 {
		return nil, nil, errors.Errorf(ctx, "KAFKA_BROKERS must be set when TASK_ID is set")
	}
	syncProducer, err := libkafka.NewSyncProducerWithName(
		ctx,
		a.KafkaBrokers,
		"agent-sentry-issue-analyzer",
	)
	if err != nil {
		return nil, nil, errors.Wrap(ctx, err, "create sync producer")
	}
	cleanup := func() {
		if err := syncProducer.Close(); err != nil {
			glog.Warningf("close sync producer failed: %v", err)
		}
	}
	return factory.CreateKafkaResultDeliverer(
		syncProducer, a.TopicPrefix, a.TaskID, a.TaskContent,
		libtime.NewCurrentDateTime(),
	), cleanup, nil
}

// buildClaudeEnv assembles the environment passed to the Claude CLI subprocess.
// The claude CLI runs prompt scripts (Bash tool) in a subprocess env built from
// an allowlist + CLAUDE_CONFIG_DIR + this map, so anything a script needs (the
// Sentry token, the repo-clone GitHub token) must be forwarded here — the pod
// secret alone is not enough (buildSubprocessEnv strips non-allowlisted vars).
// Errors are wrapped for the caller to record metrics + return.
func (a *application) buildClaudeEnv(ctx context.Context) (map[string]string, error) {
	claudeEnv := envparse.KeyValuePairs(a.ClaudeEnvRaw)
	if claudeEnv == nil {
		claudeEnv = map[string]string{}
	}
	if a.AnthropicBaseURL != "" {
		claudeEnv["ANTHROPIC_BASE_URL"] = a.AnthropicBaseURL
	}
	if a.AnthropicAuthToken != "" {
		claudeEnv["ANTHROPIC_AUTH_TOKEN"] = a.AnthropicAuthToken
	}
	if a.AnthropicModel != "" {
		claudeEnv["ANTHROPIC_MODEL"] = a.AnthropicModel.String()
	}
	// The Sentry REST token: the main binary reads it for preflight, and the
	// Bash tool contract (scripts/sentry-read.sh) needs it in the subprocess env.
	if a.SentryAPIToken != "" {
		claudeEnv["SENTRY_API_TOKEN"] = a.SentryAPIToken
	}
	a.forwardSentryTarget(claudeEnv)
	// The Jira read (scripts/jira-read.sh) needs all three in the subprocess
	// env for the same reason: buildSubprocessEnv strips non-allowlisted vars,
	// so the pod secret alone does not reach the Bash tool.
	if a.JiraCloudID != "" {
		claudeEnv["JIRA_CLOUD_ID"] = a.JiraCloudID
	}
	if a.JiraEmail != "" {
		claudeEnv["JIRA_EMAIL"] = a.JiraEmail
	}
	if a.JiraAPIToken != "" {
		claudeEnv["JIRA_API_TOKEN"] = a.JiraAPIToken
	}
	// The collector step's child (cmd/create-tasks) declares Assignee
	// required:"true", so it aborts with "Required field empty, define parameter
	// assignee or define env ASSIGNEE" when this is not forwarded — the pod env
	// alone does not reach it (buildSubprocessEnv strips non-allowlisted vars).
	// Forward only when non-empty, so a lane that sets nothing keeps the child's
	// own flag parsing in charge.
	if a.Assignee != "" {
		claudeEnv["ASSIGNEE"] = a.Assignee
	}
	// The collector step's Bash tool contract (scripts/sentry-create-tasks.sh)
	// needs the Kafka brokers + per-alert task knobs in the subprocess env —
	// the pod secret alone is not enough (buildSubprocessEnv strips
	// non-allowlisted vars). Forward only when non-empty.
	if len(a.KafkaBrokers) > 0 {
		claudeEnv["KAFKA_BROKERS"] = a.KafkaBrokers.String()
	}
	if a.TopicPrefix != "" {
		claudeEnv["TOPIC_PREFIX"] = string(a.TopicPrefix)
	}
	if a.TargetVault != "" {
		claudeEnv["TARGET_VAULT"] = a.TargetVault
	}
	// The collector step observes landed task files through git-rest
	// (scripts/vault-list.sh). Both vars must be forwarded explicitly —
	// buildSubprocessEnv strips non-allowlisted vars, so the pod secret alone
	// is not enough.
	if a.GitRestURL != "" {
		claudeEnv["GIT_REST_URL"] = a.GitRestURL
	}
	if a.VaultAPIURL != "" {
		claudeEnv["VAULT_API_URL"] = a.VaultAPIURL
	}
	if a.GatewaySecret != "" {
		claudeEnv["GATEWAY_SECRET"] = a.GatewaySecret
	}
	if a.Stage != "" {
		claudeEnv["STAGE"] = a.Stage
	}
	// Mint a GitHub App installation token and expose it as GIT_CLONE_TOKEN so
	// scripts/repo-clone.sh can clone private bborbe/seibert repos (e.g. trading).
	// Same shared App as github-pr-review-agent. Optional: when App auth is not
	// configured, no GIT_CLONE_TOKEN is set and repo-clone.sh only clones public
	// repos.
	if a.AppID != 0 && a.InstallationID != 0 && a.PEMKey != "" {
		iat, err := githubapp.MintIAT(ctx, githubapp.Config{
			AppID:          a.AppID,
			InstallationID: a.InstallationID,
			PEM:            []byte(a.PEMKey),
		})
		if err != nil {
			return nil, errors.Wrap(ctx, err, "mint github app iat")
		}
		claudeEnv["GIT_CLONE_TOKEN"] = iat
	}
	forwardProxyEnv(claudeEnv)
	return claudeEnv, nil
}

// forwardSentryTarget forwards the Sentry org and base URL to the Claude child.
// The scripts fall back to the bborbe org when these are absent
// (scripts/sentry-create-tasks.sh:63-64), so a Seibert-lane run that does not
// get them queries the wrong org and answers 403. Forward only when non-empty,
// so the baked defaults still apply on a lane that sets neither.
//
// Trimmed for the same reason validateSentryConfig trims: the scripts use
// `${SENTRY_URL:-default}`, which only defaults on EMPTY, so forwarding a
// whitespace-only value would build a malformed request URL instead of falling
// back. validateSentryConfig treats such a value as unset, and this must agree
// with it or the guard's contract stops holding one step later.
func (a *application) forwardSentryTarget(claudeEnv map[string]string) {
	if url := strings.TrimSpace(a.SentryURL); url != "" {
		claudeEnv["SENTRY_URL"] = url
	}
	if org := strings.TrimSpace(a.SentryOrg); org != "" {
		claudeEnv["SENTRY_ORG"] = org
	}
}

// proxyEnvKeys are the six egress proxy variables forwarded to the Claude
// child. NO_PROXY is comma-separated, so it cannot ride CLAUDE_ENV: that bag
// splits on commas and would keep only the first entry, sending in-cluster
// calls through the proxy.
var proxyEnvKeys = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "no_proxy",
}

// forwardProxyEnv copies the six proxy variables from this process's env into
// claudeEnv when set. The pod env carries them (the chart's
// egressProxy.injectAgentEnv renders HTTP_PROXY / HTTPS_PROXY / NO_PROXY), but
// the Claude CLI child is spawned with a fixed allowlist that strips them, so
// scripts/sentry-read.sh and scripts/repo-clone.sh (curl and git inside the
// Bash tool) would dial direct and be refused by the default-deny sandbox.
// The proxy URLs are not credentials.
func forwardProxyEnv(claudeEnv map[string]string) {
	for _, k := range proxyEnvKeys {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			claudeEnv[k] = v
		}
	}
}

// parseRepoAllowlist splits a comma-separated REPO_ALLOWLIST value into its
// non-empty, trimmed owner/name entries.
func parseRepoAllowlist(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// wrapRetryTransport returns client with its transport wrapped in the shared
// rate-limit retry round tripper. A nil transport becomes http.DefaultTransport
// first, so the wrap cannot panic on the first request. MaxWait bounds one
// wait, not the call: MaxAttempts (default 5) multiplies it, and one second
// keeps the worst case short.
func wrapRetryTransport(client *http.Client, hosts []string) *http.Client {
	if client == nil {
		client = &http.Client{}
	}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	client.Transport = libhttp.NewRoundTripperRetryWithBackoff(
		base,
		libhttp.RetryBackoffOptions{
			RetryHosts: hosts,
			MaxWait:    1 * time.Second,
		},
	)
	return client
}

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

// buildGithubClient returns an App-authenticated go-github client when App
// auth is configured, nil otherwise. The fix agent files specs through the
// GitHub Contents API using this client; a nil client makes the fix agent
// fail loudly at write time rather than at startup.
func (a *application) buildGithubClient(ctx context.Context) (*github.Client, error) {
	if a.AppID == 0 || a.InstallationID == 0 || a.PEMKey == "" {
		return nil, nil
	}
	appHTTPClient, err := githubapp.NewClient(ctx, githubapp.Config{
		AppID:          a.AppID,
		InstallationID: a.InstallationID,
		PEM:            []byte(a.PEMKey),
	})
	if err != nil {
		return nil, errors.Wrap(ctx, err, "create github app client")
	}
	apiBase := githubAPIBaseFromEnv()
	appHTTPClient = wrapRetryTransport(appHTTPClient, retryHostsFor(apiBase))
	githubClient, err := newGithubClient(appHTTPClient, apiBase)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "create github client")
	}
	return githubClient, nil
}

// validatePreflight runs the task-type-appropriate fail-fast tool/token check.
// The collector step uses its own constrained script (scripts/sentry-create-tasks.sh)
// instead of sentry-read.sh / repo-clone.sh, so it is preflighted against its
// own tool contract. The fix agent needs only the read-only repo-clone tool
// (it files specs through the GitHub API, not Bash), so it is preflighted
// against that alone. All other task types keep the triage/deep checks.
// The liveness task types (healthcheck and its deprecated alias oauth-probe,
// both bound to the same liveness agent in factory.CreateAgentProvider) skip
// preflight entirely: the liveness step only asks Claude to reply "ok" and uses
// none of the Sentry, repo-clone or Jira tools, so a lane that does not grant
// those tools — the sentry-fix and sentry-collector lanes — must still pass its
// healthcheck.
func (a *application) validatePreflight(
	ctx context.Context,
	allowedTools claudelib.AllowedTools,
) error {
	switch agentlib.TaskType(a.TaskType) {
	case agentlib.TaskTypeHealthcheck, agentlib.TaskTypeOAuthProbe:
		return nil
	}
	if a.TaskType == taskTypeSentryCollector {
		return errors.Wrap(
			ctx,
			preflight.ValidateCollectorTools(ctx, allowedTools, a.SentryAPIToken, a.VaultAPIURL),
			"sentry-collector preflight",
		)
	}
	if a.TaskType == taskTypeSentryFix {
		if err := preflight.ValidateRepoCloneTools(ctx, allowedTools); err != nil {
			return errors.Wrap(ctx, err, "sentry-fix preflight")
		}
		return nil
	}
	if err := preflight.ValidateSentryTools(ctx, allowedTools, a.SentryAPIToken); err != nil {
		return errors.Wrap(ctx, err, "sentry preflight")
	}
	if err := preflight.ValidateRepoCloneTools(ctx, allowedTools); err != nil {
		return errors.Wrap(ctx, err, "repo-clone preflight")
	}
	// The `already-tracked` verdict asks whether an open Jira ticket already
	// covers the alert. Without the read that half of the verdict is an
	// unbacked judgment, so a missing grant/token fails here rather than
	// silently degrading the verdict.
	if err := preflight.ValidateJiraTools(
		ctx,
		allowedTools,
		a.JiraCloudID,
		a.JiraEmail,
		a.JiraAPIToken,
	); err != nil {
		return errors.Wrap(ctx, err, "jira preflight")
	}
	return nil
}

// buildProvider assembles the multi-agent provider. Extracted from Run for the
// same reason buildClaudeEnv / buildGithubClient are: Run's funlen budget.
// a.Assignee is this lane's own identity, read from the ASSIGNEE env the chart
// injects from the lane's env: block.
func (a *application) buildProvider(
	claudeEnv map[string]string,
	githubClient *github.Client,
	repoAllowlist []string,
	verdictMetrics metrics.Metrics,
) agentlib.AgentProvider {
	return factory.CreateAgentProvider(
		a.ClaudeConfigDir,
		a.AgentDir,
		claudelib.ParseAllowedTools(a.AllowedToolsRaw),
		a.AnthropicModel,
		claudeEnv,
		envparse.KeyValuePairs(a.EnvContextRaw),
		a.Assignee,
		libtime.NewCurrentDateTime(),
		githubClient,
		repoAllowlist,
		a.SentryAPIToken,
		a.SentryURL,
		a.SentryOrg,
		verdictMetrics,
	)
}

// validateSentryConfig refuses a lane that sets exactly one of SENTRY_URL and
// SENTRY_ORG. The two are paired per lane, and the per-value fallback would
// otherwise build a cross-org request — `https://seibert-group.sentry.io/api/0`
// with org `bborbe` — which 404s on every lookup with no hint that the config
// was the problem. That is the same opaque 404 this lane already spent a day
// on, so it fails loudly instead. A lane that sets neither keeps the personal
// defaults, which is the personal lane's own configuration.
func (a *application) validateSentryConfig(ctx context.Context) error {
	// Trimmed, not compared raw: APIBaseURL and OrgOrDefault trim before
	// defaulting, so a whitespace-only value would pass a raw emptiness check
	// and then be treated as unset downstream — pairing the personal base with
	// the lane's org, which is the cross-org request this guard exists to
	// prevent.
	rawURL := strings.TrimSpace(a.SentryURL)
	rawOrg := strings.TrimSpace(a.SentryOrg)
	if (rawURL == "") == (rawOrg == "") {
		return nil
	}
	return errors.Errorf(
		ctx,
		"SENTRY_URL and SENTRY_ORG must be set together: url=%q org=%q",
		a.SentryURL,
		a.SentryOrg,
	)
}

// newGitHubAPIRecorder builds the recorder that stamps this run's service,
// credential (App id) and cluster labels onto the github_api_* counters.
func (a *application) newGitHubAPIRecorder(
	registry prometheus.Registerer,
) githubapimetrics.GitHubAPIRecorder {
	return githubapimetrics.NewGitHubAPIRecorder(
		registry,
		githubapimetrics.GitHubAPILabels{
			Service:    a.Assignee,
			Credential: strconv.FormatInt(a.AppID, 10),
			Cluster:    a.Cluster,
		},
	)
}

// setupMetrics registers both metric sets and returns the pusher cleanup.
// Extracted from Run for the same reason buildClaudeEnv / buildGithubClient
// are: Run's funlen budget.
//
// Two registries and two pushers, deliberately:
//
//   - The agent_job_* series keep their existing grouping key
//     (job=agent_job_<agent>, agent, task_type) and their PUT semantics. The
//     agent-job-failure-loop alert depends on that: it counts distinct PUTs
//     onto ONE agent_job_last_run_timestamp_seconds series, so adding a
//     per-run label here would leave every series with a single sample, read 0
//     changes, and silence the alert.
//
//   - The verdict counter gets its own registry and a per-run grouping key. It
//     cannot ride the group above: the pushgateway replaces a group's metric
//     families on PUT, so a counter in that group is overwritten by the next
//     run and can never accumulate. One group per run makes the runs coexist
//     as distinct series, readable as
//     `sum by (verdict) (last_over_time(agent_job_verdicts_total[<window>]))`.
//
// runLabel is derived from the process — one value per run — never generated
// per push: a per-push id would fragment the series count without adding
// information.
func (a *application) setupMetrics(
	ctx context.Context,
	runLabel string,
) (libmetrics.JobMetrics, metrics.Metrics, githubapimetrics.GitHubAPIRecorder, func()) {
	registry := prometheus.NewRegistry()
	jobMetrics := libmetrics.NewJobMetrics(registry, libtime.NewCurrentDateTime())
	pusher := push.New(a.PushgatewayURL, libmetrics.BuildJobMetricsName(agentName)).
		Grouping("agent", agentName).
		Grouping("task_type", a.TaskType).
		Collector(registry)

	verdictRegistry := prometheus.NewRegistry()
	verdictMetrics := metrics.NewMetrics(verdictRegistry)
	// The github_api_* counters ride the fixed group above, not the per-run
	// verdict group: a counter in a per-run group is a single-sample series and
	// increase() reads zero. In the fixed group they are accumulated across runs
	// by the read-back below.
	githubAPIRecorder := a.newGitHubAPIRecorder(registry)
	verdictPusher := push.New(a.PushgatewayURL, libmetrics.BuildJobMetricsName(agentName)).
		Grouping("agent", agentName).
		Grouping("task_type", a.TaskType).
		Grouping("run", runLabel).
		Collector(verdictRegistry)

	return jobMetrics, verdictMetrics, githubAPIRecorder, func() {
		// The pushgateway replaces the group's series on every push, so the
		// previous group's counter values are read back and added to this run's
		// counters first: the pushed value is then cumulative across runs and
		// increase() counts each run instead of reading a flat series. A failed
		// read-back is logged and the run still pushes its own values.
		if err := githubapimetrics.AccumulatePreviousCounters(
			ctx, nil, a.PushgatewayURL, a.pushGroupLabels(), githubAPIRecorder,
		); err != nil {
			glog.Warningf("accumulate previous github api counters failed: %v", err)
		}
		if err := pusher.PushContext(ctx); err != nil {
			glog.Warningf("prometheus push failed: %v", err)
		} else {
			glog.V(2).Infof("prometheus push completed")
		}
		if err := verdictPusher.PushContext(ctx); err != nil {
			glog.Warningf("prometheus verdict push failed: %v", err)
		} else {
			glog.V(2).Infof("prometheus verdict push completed")
		}
	}
}

func (a *application) Run(ctx context.Context, _ libsentry.Client) error {
	start := libtime.NewCurrentDateTime().Now().Time()
	runLabel := strconv.FormatInt(start.Unix(), 10)
	jobMetrics, verdictMetrics, githubAPIRecorder, pushMetrics := a.setupMetrics(ctx, runLabel)
	defer pushMetrics()
	http.DefaultTransport = githubapimetrics.NewGitHubAPITransport(
		http.DefaultTransport,
		githubAPIRecorder,
	)

	glog.V(2).Infof("agent-sentry-issue-analyzer started phase=%s", a.Phase)

	if err := a.validateSentryConfig(ctx); err != nil {
		jobMetrics.RecordRun(agentlib.AgentStatusFailed)
		jobMetrics.RecordDuration(time.Since(start))
		return err
	}

	deliverer, cleanup, err := a.createDeliverer(ctx)
	if err != nil {
		jobMetrics.RecordRun(agentlib.AgentStatusFailed)
		jobMetrics.RecordDuration(time.Since(start))
		return errors.Wrap(ctx, err, "create deliverer")
	}
	defer cleanup()

	claudeEnv, err := a.buildClaudeEnv(ctx)
	if err != nil {
		jobMetrics.RecordRun(agentlib.AgentStatusFailed)
		jobMetrics.RecordDuration(time.Since(start))
		return err
	}

	allowedTools := claudelib.ParseAllowedTools(a.AllowedToolsRaw)
	if err := a.validatePreflight(ctx, allowedTools); err != nil {
		jobMetrics.RecordRun(agentlib.AgentStatusFailed)
		jobMetrics.RecordDuration(time.Since(start))
		return err
	}

	githubClient, err := a.buildGithubClient(ctx)
	if err != nil {
		jobMetrics.RecordRun(agentlib.AgentStatusFailed)
		jobMetrics.RecordDuration(time.Since(start))
		return err
	}
	repoAllowlist := parseRepoAllowlist(a.RepoAllowlist)

	provider := a.buildProvider(claudeEnv, githubClient, repoAllowlist, verdictMetrics)
	agent, err := provider.Get(ctx, agentlib.TaskType(a.TaskType))
	if err != nil {
		jobMetrics.RecordRun(agentlib.AgentStatusFailed)
		jobMetrics.RecordDuration(time.Since(start))
		return errors.Wrap(ctx, err, "select agent for task_type")
	}

	result, err := agent.Run(ctx, a.Phase, a.TaskContent, deliverer)
	if err != nil {
		jobMetrics.RecordRun(agentlib.AgentStatusFailed)
		jobMetrics.RecordDuration(time.Since(start))
		return errors.Wrap(ctx, err, "agent run failed")
	}
	if result == nil {
		// agent.Run returns (nil, nil) when every step in the phase skipped
		// (ShouldRun=false, e.g. the phase's output section already exists from
		// a prior run) or the phase has no registered steps. Deliver a Failed
		// result so the task reaches a terminal state, then exit 0 — a no-op
		// completion, never a controller retry (mirrors agent-lib unsupportedPhase).
		jobMetrics.RecordRun(agentlib.AgentStatusFailed)
		jobMetrics.RecordDuration(time.Since(start))
		return a.deliverNilResult(ctx, deliverer)
	}
	jobMetrics.RecordRun(result.Status)
	jobMetrics.RecordDuration(time.Since(start))
	return agentlib.PrintResult(ctx, result)
}

// deliverNilResult publishes a Failed result for a phase whose steps all
// skipped or were never registered (agent.Run returned (nil, nil)), naming
// the phase so the failure is diagnosable in the task body. Returns nil on
// success so the process exits 0 and the Job never re-enters the controller
// retry loop; a deliver failure is wrapped and returned so the controller
// retries (bounded).
func (a *application) deliverNilResult(
	ctx context.Context,
	deliverer agentlib.ResultDeliverer,
) error {
	failedResult := &agentlib.Result{
		Status: agentlib.AgentStatusFailed,
		Message: fmt.Sprintf(
			"agent run returned nil result (all steps skipped for phase %s)",
			a.Phase,
		),
	}
	if err := deliverer.DeliverResult(ctx, agentlib.AgentResultInfo{
		Status:  failedResult.Status,
		Message: failedResult.Message,
	}); err != nil {
		return errors.Wrapf(ctx, err, "deliver nil-result failure")
	}
	return nil
}

// pushGroupLabels returns the pushgateway grouping labels of this run's group,
// used to read the previous run's counter values back before the push.
func (a *application) pushGroupLabels() map[string]string {
	return map[string]string{
		"job":       libmetrics.BuildJobMetricsName(agentName),
		"agent":     agentName,
		"task_type": a.TaskType,
	}
}
