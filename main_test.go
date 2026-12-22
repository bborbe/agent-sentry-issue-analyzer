// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

//go:generate go run github.com/maxbrunsfeld/counterfeiter/v6@v6.12.2 -generate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	agentlib "github.com/bborbe/agent"
	claudelib "github.com/bborbe/agent/claude"
	agentmocks "github.com/bborbe/agent/mocks"
	"github.com/bborbe/argument/v2"
	"github.com/bborbe/errors"
	"github.com/bborbe/vault-cli/pkg/domain"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/format"
	"github.com/onsi/gomega/gexec"
	"github.com/prometheus/client_golang/prometheus"
)

// NOTE: The "Compiles" spec spawns a child `go build` via gexec. This was
// removed at one point because spawning a child process from a
// race-instrumented test binary segfaults on the GH Actions runner (works
// locally; only reproduces on Linux CI under -race). CI runs with -race=false
// (Makefile.precommit default), so the check is safe here. See vault note
// [[Github Workflow Actions]] gotchas for the full diagnosis.

var _ = Describe("Main", func() {
	It("Compiles", func() {
		var err error
		_, err = gexec.Build(".", "-mod=mod", "-buildvcs=false")
		Expect(err).NotTo(HaveOccurred())
	})
})

var _ = Describe("application", func() {
	Describe("buildClaudeEnv", func() {
		It("forwards the six egress proxy keys to the Claude child", func() {
			t := GinkgoT()
			t.Setenv("HTTP_PROXY", "http://egress-proxy.agent-sandbox.svc.cluster.local:8888")
			t.Setenv("HTTPS_PROXY", "http://egress-proxy.agent-sandbox.svc.cluster.local:8888")
			t.Setenv("NO_PROXY", ".svc.cluster.local,claude-code-router-prod.agent")
			t.Setenv("http_proxy", "http://egress-proxy.agent-sandbox.svc.cluster.local:8888")
			t.Setenv("https_proxy", "http://egress-proxy.agent-sandbox.svc.cluster.local:8888")
			t.Setenv("no_proxy", ".svc.cluster.local,claude-code-router-prod.agent")
			t.Setenv("SOME_TOKEN", "must-not-leak")

			app := &application{}
			env, err := app.buildClaudeEnv(context.Background())

			Expect(err).NotTo(HaveOccurred())
			Expect(
				env,
			).To(HaveKeyWithValue("HTTPS_PROXY", "http://egress-proxy.agent-sandbox.svc.cluster.local:8888"))
			Expect(
				env,
			).To(HaveKeyWithValue("NO_PROXY", ".svc.cluster.local,claude-code-router-prod.agent"))
			Expect(
				env,
			).To(HaveKeyWithValue("https_proxy", "http://egress-proxy.agent-sandbox.svc.cluster.local:8888"))
			Expect(env).NotTo(HaveKey("SOME_TOKEN"))
		})

		It("omits the proxy keys when unset", func() {
			t := GinkgoT()
			for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
				t.Setenv(k, "")
			}

			app := &application{}
			env, err := app.buildClaudeEnv(context.Background())

			Expect(err).NotTo(HaveOccurred())
			Expect(env).NotTo(HaveKey("HTTPS_PROXY"))
			Expect(env).NotTo(HaveKey("NO_PROXY"))
		})

		It("forwards SENTRY_URL and SENTRY_ORG to the Claude child", func() {
			app := &application{
				SentryURL: "https://seibert-group.sentry.io",
				SentryOrg: "seibert-group",
			}
			env, err := app.buildClaudeEnv(context.Background())

			Expect(err).NotTo(HaveOccurred())
			Expect(env).To(HaveKeyWithValue("SENTRY_URL", "https://seibert-group.sentry.io"))
			Expect(env).To(HaveKeyWithValue("SENTRY_ORG", "seibert-group"))
		})

		It("omits SENTRY_URL and SENTRY_ORG when unset", func() {
			app := &application{}
			env, err := app.buildClaudeEnv(context.Background())

			Expect(err).NotTo(HaveOccurred())
			Expect(env).NotTo(HaveKey("SENTRY_URL"))
			Expect(env).NotTo(HaveKey("SENTRY_ORG"))
		})

		It("forwards ASSIGNEE to the Claude child", func() {
			app := &application{Assignee: "sentry-analyzer-agent"}
			env, err := app.buildClaudeEnv(context.Background())

			Expect(err).NotTo(HaveOccurred())
			Expect(env).To(HaveKeyWithValue("ASSIGNEE", "sentry-analyzer-agent"))
		})

		It("omits ASSIGNEE when empty", func() {
			// Assignee's zero value IS the empty string, so this covers both
			// the unset lane and one that sets ASSIGNEE="".
			app := &application{Assignee: ""}
			env, err := app.buildClaudeEnv(context.Background())

			Expect(err).NotTo(HaveOccurred())
			Expect(env).NotTo(HaveKey("ASSIGNEE"))
		})
	})

	Describe("deliverNilResult", func() {
		var (
			ctx       context.Context
			deliverer *agentmocks.AgentResultDeliverer
		)

		BeforeEach(func() {
			ctx = context.Background()
			deliverer = &agentmocks.AgentResultDeliverer{}
		})

		It("delivers a Failed result naming the phase and returns nil", func() {
			app := &application{Phase: domain.TaskPhase("planning")}
			err := app.deliverNilResult(ctx, deliverer)
			Expect(err).NotTo(HaveOccurred())
			Expect(deliverer.DeliverResultCallCount()).To(Equal(1))
			_, info := deliverer.DeliverResultArgsForCall(0)
			Expect(info.Status).To(Equal(agentlib.AgentStatusFailed))
			Expect(info.Message).To(ContainSubstring("planning"))
		})

		It("wraps and returns a deliver failure", func() {
			deliverer.DeliverResultReturns(errors.New(ctx, "simulated deliver failure"))
			app := &application{Phase: domain.TaskPhase("planning")}
			err := app.deliverNilResult(ctx, deliverer)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("deliver nil-result failure"))
			Expect(deliverer.DeliverResultCallCount()).To(Equal(1))
		})
	})
})

var _ = Describe("parseRepoAllowlist", func() {
	It("splits a comma-separated list into trimmed non-empty entries", func() {
		Expect(parseRepoAllowlist("bborbe/trading, bborbe/kafka ,")).To(Equal([]string{
			"bborbe/trading", "bborbe/kafka",
		}))
	})

	It("returns nil for an empty value", func() {
		Expect(parseRepoAllowlist("")).To(BeEmpty())
	})
})

var _ = Describe("buildGithubClient", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("returns nil when App auth is not configured", func() {
		client, err := (&application{}).buildGithubClient(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(client).To(BeNil())
	})

	It("returns nil when only part of App auth is configured", func() {
		client, err := (&application{AppID: 1, InstallationID: 2}).buildGithubClient(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(client).To(BeNil())
	})

	It("returns an error when App auth is configured with an invalid PEM", func() {
		app := &application{AppID: 1, InstallationID: 2, PEMKey: "not a pem"}
		client, err := app.buildGithubClient(ctx)
		Expect(err).To(HaveOccurred())
		Expect(client).To(BeNil())
	})
})

var _ = AfterSuite(func() {
	gexec.CleanupBuildArtifacts()
})

// validateSentryConfig refuses a lane that sets exactly one of the pair. The
// failure it prevents is not cosmetic: the two values are resolved
// independently, so a half-set lane builds a request to one org's host with
// another org's slug and 404s on every lookup with nothing naming the config.
var _ = Describe("validateSentryConfig", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("accepts a lane that sets neither, keeping the personal defaults", func() {
		app := &application{}
		Expect(app.validateSentryConfig(ctx)).To(Succeed())
	})

	It("accepts a lane that sets both", func() {
		app := &application{
			SentryURL: "https://seibert-group.sentry.io",
			SentryOrg: "seibert-group",
		}
		Expect(app.validateSentryConfig(ctx)).To(Succeed())
	})

	It("refuses a lane that sets only the org", func() {
		app := &application{SentryOrg: "seibert-group"}
		err := app.validateSentryConfig(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must be set together"))
	})

	It("refuses a lane that sets only the URL", func() {
		app := &application{SentryURL: "https://seibert-group.sentry.io"}
		err := app.validateSentryConfig(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must be set together"))
	})

	// The downstream resolvers trim before defaulting, so a whitespace-only
	// value reads as unset there. Comparing the raw field would let it through
	// here and produce exactly the cross-org pairing this guard exists to stop.
	It("treats a whitespace-only value as unset rather than as a set pair", func() {
		app := &application{SentryURL: "   ", SentryOrg: "seibert-group"}
		err := app.validateSentryConfig(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must be set together"))
	})

	It("accepts a lane whose values carry surrounding whitespace", func() {
		app := &application{
			SentryURL: "  https://seibert-group.sentry.io  ",
			SentryOrg: " seibert-group ",
		}
		Expect(app.validateSentryConfig(ctx)).To(Succeed())
	})
})

// forwardSentryTarget must agree with validateSentryConfig's trim contract: the
// scripts use ${VAR:-default}, which only defaults on empty, so forwarding a
// whitespace-only value would build a malformed URL rather than falling back.
var _ = Describe("forwardSentryTarget", func() {
	It("forwards both values when set", func() {
		env := map[string]string{}
		(&application{
			SentryURL: "https://seibert-group.sentry.io",
			SentryOrg: "seibert-group",
		}).forwardSentryTarget(env)
		Expect(env).To(Equal(map[string]string{
			"SENTRY_URL": "https://seibert-group.sentry.io",
			"SENTRY_ORG": "seibert-group",
		}))
	})

	It("forwards nothing on a lane that sets neither", func() {
		env := map[string]string{}
		(&application{}).forwardSentryTarget(env)
		Expect(env).To(BeEmpty())
	})

	It("treats an all-whitespace pair as unset, so the scripts keep their defaults", func() {
		env := map[string]string{}
		(&application{SentryURL: "  ", SentryOrg: "   "}).forwardSentryTarget(env)
		Expect(env).To(BeEmpty())
	})

	It("forwards a real pair trimmed", func() {
		env := map[string]string{}
		(&application{
			SentryURL: "  https://seibert-group.sentry.io  ",
			SentryOrg: " seibert-group ",
		}).forwardSentryTarget(env)
		Expect(env).To(Equal(map[string]string{
			"SENTRY_URL": "https://seibert-group.sentry.io",
			"SENTRY_ORG": "seibert-group",
		}))
	})
})

var _ = Describe("validatePreflight", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	DescribeTable("skips the tool/token preflight for the liveness task types",
		func(taskType string) {
			app := &application{TaskType: taskType}
			Expect(app.validatePreflight(ctx, claudelib.AllowedTools{})).To(Succeed())
		},
		Entry("healthcheck", string(agentlib.TaskTypeHealthcheck)),
		Entry("oauth-probe", string(agentlib.TaskTypeOAuthProbe)),
	)

	DescribeTable("keeps the preflight for every other task type",
		func(taskType, wantSubstring string) {
			app := &application{TaskType: taskType}
			err := app.validatePreflight(ctx, claudelib.AllowedTools{})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(wantSubstring))
		},
		Entry("triage", "sentry-issue-analyzer", "sentry preflight failed"),
		Entry("unknown default", "unknown", "sentry preflight failed"),
		Entry("fix", taskTypeSentryFix, "sentry-fix preflight"),
		Entry("collector", taskTypeSentryCollector, "sentry-collector preflight failed"),
	)

	It("also reports the repo-clone failure for the fix task type", func() {
		app := &application{TaskType: taskTypeSentryFix}
		err := app.validatePreflight(ctx, claudelib.AllowedTools{})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("repo-clone preflight failed"))
	})

	// The skip is unconditional for liveness types, not merely a side effect of
	// an empty tool set: a partial grant that fails the triage path must still
	// pass a healthcheck.
	It("skips preflight for a healthcheck even with a partial tool grant", func() {
		app := &application{TaskType: string(agentlib.TaskTypeHealthcheck)}
		allowedTools := claudelib.AllowedTools{"Bash(scripts/repo-clone.sh:*)"}
		Expect(app.validatePreflight(ctx, allowedTools)).To(Succeed())
	})
})

var _ = Describe("newGithubClient", func() {
	It("issues a request against the stub base", func() {
		var gotPath string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1}`))
		}))
		defer server.Close()

		client, err := newGithubClient(server.Client(), server.URL)
		Expect(err).NotTo(HaveOccurred())

		repo, _, err := client.Repositories.Get(context.Background(), "owner", "repo")
		Expect(err).NotTo(HaveOccurred())
		Expect(repo.GetID()).To(Equal(int64(1)))
		Expect(gotPath).To(Equal("/repos/owner/repo"))
	})

	It("collapses a doubled trailing slash so the request path stays clean", func() {
		var gotPath string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1}`))
		}))
		defer server.Close()

		client, err := newGithubClient(server.Client(), server.URL+"//")
		Expect(err).NotTo(HaveOccurred())

		_, _, err = client.Repositories.Get(context.Background(), "owner", "repo")
		Expect(err).NotTo(HaveOccurred())
		Expect(gotPath).To(Equal("/repos/owner/repo"))
	})
})

var _ = Describe("githubAPIBaseFromEnv", func() {
	It("defaults to the production base when unset", func() {
		GinkgoT().Setenv("GITHUB_API_BASE_URL", "")

		Expect(githubAPIBaseFromEnv()).To(Equal("https://api.github.com"))
	})

	It("uses the override with its trailing slash trimmed", func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1}`))
		}))
		defer server.Close()

		GinkgoT().Setenv("GITHUB_API_BASE_URL", server.URL+"/")
		Expect(githubAPIBaseFromEnv()).To(Equal(server.URL))

		GinkgoT().Setenv("GITHUB_API_BASE_URL", "  "+server.URL+"  ")
		Expect(githubAPIBaseFromEnv()).To(Equal(server.URL))

		client, err := newGithubClient(server.Client(), githubAPIBaseFromEnv())
		Expect(err).NotTo(HaveOccurred())
		_, _, err = client.Repositories.Get(context.Background(), "owner", "repo")
		Expect(err).NotTo(HaveOccurred())
	})
})

var _ = Describe("retryHostsFor", func() {
	It("returns only api.github.com for the production base", func() {
		Expect(retryHostsFor("https://api.github.com")).To(Equal([]string{"api.github.com"}))
	})

	It("strips the port when the override keeps the api.github.com hostname", func() {
		Expect(retryHostsFor("http://api.github.com:8080")).To(Equal([]string{"api.github.com"}))
	})

	It("adds the override host when it differs", func() {
		Expect(retryHostsFor("http://127.0.0.1:9999")).To(Equal([]string{
			"api.github.com", "127.0.0.1",
		}))
	})

	It("falls back to api.github.com when the override cannot be parsed", func() {
		Expect(retryHostsFor("not a url")).To(Equal([]string{"api.github.com"}))
	})

	It("drives the override host through the retry layer", func() {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1}`))
		}))
		defer server.Close()

		hosts := retryHostsFor(server.URL)
		wrapped := wrapRetryTransport(server.Client(), hosts)
		client, err := newGithubClient(wrapped, server.URL)
		Expect(err).NotTo(HaveOccurred())

		_, _, err = client.Repositories.Get(context.Background(), "owner", "repo")
		Expect(err).NotTo(HaveOccurred())
		Expect(requests.Load()).To(Equal(int32(2)))
	})
})

var _ = Describe("wrapRetryTransport", func() {
	It("retries a rate-limited response from a retry host", func() {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		client := wrapRetryTransport(&http.Client{}, []string{"127.0.0.1"})
		resp, err := client.Get(server.URL)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Body.Close()).To(Succeed())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(requests.Load()).To(Equal(int32(2)))
	})

	It("leaves a non-nil transport when the client had none", func() {
		client := wrapRetryTransport(&http.Client{}, []string{"api.github.com"})
		Expect(client.Transport).NotTo(BeNil())
		Expect(client.Transport).NotTo(BeIdenticalTo(http.DefaultTransport))
	})

	It("returns the rate-limited response instead of waiting beyond the budget", func() {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Retry-After", "4")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer server.Close()

		client := wrapRetryTransport(&http.Client{}, []string{"127.0.0.1"})
		start := time.Now()
		resp, err := client.Get(server.URL)
		elapsed := time.Since(start)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Body.Close()).To(Succeed())
		Expect(resp.StatusCode).To(Equal(http.StatusTooManyRequests))
		Expect(requests.Load()).To(Equal(int32(1)))
		Expect(elapsed).To(BeNumerically("<", 5*time.Second))
	})
})

var _ = Describe("newGitHubAPIRecorder", func() {
	gatherLabels := func(registry *prometheus.Registry) []map[string]string {
		families, err := registry.Gather()
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		var out []map[string]string
		for _, family := range families {
			if family.GetName() != "github_api_calls_total" {
				continue
			}
			for _, metric := range family.GetMetric() {
				labels := map[string]string{}
				for _, pair := range metric.GetLabel() {
					labels[pair.GetName()] = pair.GetValue()
				}
				out = append(out, labels)
			}
		}
		return out
	}

	It("stamps each role's service, App id and cluster onto the counters", func() {
		cases := []struct {
			assignee string
			appID    int64
			wantID   string
		}{
			{assignee: "sentry-fix-agent", appID: 4931537, wantID: "4931537"},
			{assignee: "sentry-analyzer-agent", appID: 4710998, wantID: "4710998"},
		}
		for _, tc := range cases {
			registry := prometheus.NewRegistry()
			app := &application{
				Assignee: tc.assignee,
				AppID:    tc.appID,
				Cluster:  "nuke-prod",
			}
			recorder := app.newGitHubAPIRecorder(registry)
			req, err := http.NewRequest(
				http.MethodGet,
				"https://api.github.com/repos/o/r",
				nil,
			)
			Expect(err).NotTo(HaveOccurred())
			recorder.Record(req, &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
			}, nil)

			series := gatherLabels(registry)
			Expect(series).NotTo(BeEmpty())
			for _, labels := range series {
				Expect(labels).To(HaveKeyWithValue("service", tc.assignee))
				Expect(labels).To(HaveKeyWithValue("credential", tc.wantID))
				Expect(labels).To(HaveKeyWithValue("cluster", "nuke-prod"))
			}
		}
	})
})

var _ = Describe("CLUSTER configuration", func() {
	It("reads CLUSTER from the environment", func() {
		app := &application{}
		Expect(argument.ParseEnv(
			context.Background(),
			app,
			[]string{"CLUSTER=nuke-prod"},
		)).To(Succeed())
		Expect(app.Cluster).To(Equal("nuke-prod"))
	})

	It("defaults CLUSTER to nuke when unset", func() {
		app := &application{}
		defaults, err := argument.DefaultValues(context.Background(), app)
		Expect(err).NotTo(HaveOccurred())
		Expect(argument.Fill(context.Background(), app, defaults)).To(Succeed())
		Expect(app.Cluster).To(Equal("nuke"))
	})
})

func TestSuite(t *testing.T) {
	time.Local = time.UTC
	format.TruncatedDiff = false
	RegisterFailHandler(Fail)
	suiteConfig, reporterConfig := GinkgoConfiguration()
	suiteConfig.Timeout = 60 * time.Second
	RunSpecs(t, "Main Suite", suiteConfig, reporterConfig)
}
