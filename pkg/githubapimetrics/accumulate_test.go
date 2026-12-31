// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package githubapimetrics_test

import (
	"context"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/agent-sentry-issue-analyzer/pkg/githubapimetrics"
)

const pushgatewayMetrics = `# HELP github_api_calls_total GitHub API calls by calling service
# TYPE github_api_calls_total counter
github_api_calls_total{agent="claude-agent",bucket="core",cluster="nuke-prod",credential="4931537",instance="",job="agent_job_claude_agent",outcome="success",service="sentry-fix-agent",task_type="sentry-fix"} 15
github_api_calls_total{agent="claude-agent",bucket="core",cluster="nuke-prod",credential="4931537",instance="",job="agent_job_claude_agent",outcome="error",service="sentry-fix-agent",task_type="sentry-fix"} 1
github_api_calls_total{agent="claude-agent",bucket="core",cluster="nuke-prod",credential="4931537",instance="",job="agent_job_claude_agent",outcome="success",service="sentry-fix-agent",task_type="other"} 7
github_api_calls_total{agent="other-agent",bucket="core",cluster="nuke-prod",credential="999",instance="",job="agent_job_claude_agent",outcome="success",service="sentry-fix-agent",task_type="sentry-fix"} 50
# HELP github_api_rate_limited_total GitHub API responses that were rate limited
# TYPE github_api_rate_limited_total counter
github_api_rate_limited_total{agent="claude-agent",bucket="core",class="unclassified",cluster="nuke-prod",credential="4931537",instance="",job="agent_job_claude_agent",service="sentry-fix-agent",task_type="sentry-fix"} 2
`

func accumulateGroupMatch() map[string]string {
	return map[string]string{
		"job":       "agent_job_claude_agent",
		"agent":     "claude-agent",
		"task_type": "sentry-fix",
	}
}

var _ = Describe("Previous counter accumulation", func() {
	It("reads only the previous values pushed under the matching group", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.URL.Path).To(Equal("/metrics"))
			_, _ = w.Write([]byte(pushgatewayMetrics))
		}))
		DeferCleanup(srv.Close)

		previous, err := githubapimetrics.ReadPreviousCounters(
			context.Background(), srv.Client(), srv.URL, accumulateGroupMatch(),
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(previous.Calls).To(ConsistOf(
			githubapimetrics.CounterValue{Bucket: "core", Outcome: "success", Value: 15},
			githubapimetrics.CounterValue{Bucket: "core", Outcome: "error", Value: 1},
		))
		Expect(previous.RateLimited).To(ConsistOf(
			githubapimetrics.CounterValue{Bucket: "core", Class: "unclassified", Value: 2},
		))
	})

	It("adds the previous values to this run's counters so the next push is cumulative", func() {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(pushgatewayMetrics))
		}))
		DeferCleanup(srv.Close)

		registry := prometheus.NewRegistry()
		recorder := githubapimetrics.NewGitHubAPIRecorder(registry, defaultLabels)
		recorder.AddCalls("core", "success", 1)
		recorder.AddCalls("core", "error", 1)
		recorder.AddRateLimited("core", "unclassified", 1)

		Expect(githubapimetrics.AccumulatePreviousCounters(
			context.Background(), srv.Client(), srv.URL, accumulateGroupMatch(), recorder,
		)).To(Succeed())

		calls := gatherCalls(registry)
		Expect(calls[seriesKey{bucket: "core", outcome: "success"}]).To(Equal(16.0))
		Expect(calls[seriesKey{bucket: "core", outcome: "error"}]).To(Equal(2.0))
		limited := gatherRateLimited(registry)
		Expect(limited[seriesKey{bucket: "core", class: "unclassified"}]).To(Equal(3.0))
	})

	It(
		"returns an error when the pushgateway answers non-200 and leaves the counts unchanged",
		func() {
			srv := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				}),
			)
			DeferCleanup(srv.Close)

			registry := prometheus.NewRegistry()
			recorder := githubapimetrics.NewGitHubAPIRecorder(registry, defaultLabels)
			recorder.AddCalls("core", "success", 1)

			err := githubapimetrics.AccumulatePreviousCounters(
				context.Background(), srv.Client(), srv.URL, accumulateGroupMatch(), recorder,
			)
			Expect(err).To(HaveOccurred())
			calls := gatherCalls(registry)
			Expect(calls[seriesKey{bucket: "core", outcome: "success"}]).To(Equal(1.0))
		},
	)
})
