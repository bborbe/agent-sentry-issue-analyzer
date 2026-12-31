// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package githubapimetrics_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/agent-sentry-issue-analyzer/pkg/githubapimetrics"
)

func newRequest(method, url string) *http.Request {
	req, err := http.NewRequest(method, url, nil)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return req
}

func newResponse(status int, headers map[string]string) *http.Response {
	h := http.Header{}
	for key, value := range headers {
		h.Set(key, value)
	}
	return &http.Response{StatusCode: status, Header: h}
}

func newResponseWithBody(status int, headers map[string]string, body string) *http.Response {
	resp := newResponse(status, headers)
	resp.Body = io.NopCloser(strings.NewReader(body))
	return resp
}

type seriesKey struct {
	bucket  string
	outcome string
	class   string
}

func gatherCalls(registry *prometheus.Registry) map[seriesKey]float64 {
	families, err := registry.Gather()
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	out := map[seriesKey]float64{}
	for _, family := range families {
		if family.GetName() != "github_api_calls_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			key := seriesKey{}
			for _, label := range metric.GetLabel() {
				switch label.GetName() {
				case "bucket":
					key.bucket = label.GetValue()
				case "outcome":
					key.outcome = label.GetValue()
				}
			}
			out[key] = metric.GetCounter().GetValue()
		}
	}
	return out
}

func gatherRateLimited(registry *prometheus.Registry) map[seriesKey]float64 {
	families, err := registry.Gather()
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	out := map[seriesKey]float64{}
	for _, family := range families {
		if family.GetName() != "github_api_rate_limited_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			key := seriesKey{}
			for _, label := range metric.GetLabel() {
				switch label.GetName() {
				case "bucket":
					key.bucket = label.GetValue()
				case "class":
					key.class = label.GetValue()
				}
			}
			out[key] = metric.GetCounter().GetValue()
		}
	}
	return out
}

var defaultLabels = githubapimetrics.GitHubAPILabels{
	Service:    "sentry-fix-agent",
	Credential: "4931537",
	Cluster:    "nuke-prod",
}

var _ = Describe("GitHubAPIRecorder", func() {
	var (
		registry *prometheus.Registry
		recorder githubapimetrics.GitHubAPIRecorder
	)

	BeforeEach(func() {
		registry = prometheus.NewRegistry()
		recorder = githubapimetrics.NewGitHubAPIRecorder(registry, defaultLabels)
	})

	It("pre-initializes every bounded combination to zero", func() {
		calls := gatherCalls(registry)
		Expect(calls).To(HaveLen(6))
		for _, bucket := range []string{
			githubapimetrics.GitHubAPIBucketCore,
			githubapimetrics.GitHubAPIBucketSearch,
			githubapimetrics.GitHubAPIBucketGraphQL,
		} {
			for _, outcome := range []string{"success", "error"} {
				Expect(calls[seriesKey{bucket: bucket, outcome: outcome}]).To(Equal(0.0))
			}
		}

		rateLimited := gatherRateLimited(registry)
		Expect(rateLimited).To(HaveLen(9))
		for _, bucket := range []string{
			githubapimetrics.GitHubAPIBucketCore,
			githubapimetrics.GitHubAPIBucketSearch,
			githubapimetrics.GitHubAPIBucketGraphQL,
		} {
			for _, class := range []string{
				githubapimetrics.GitHubAPIClassPrimary,
				githubapimetrics.GitHubAPIClassSecondary,
				githubapimetrics.GitHubAPIClassUnclassified,
			} {
				Expect(rateLimited[seriesKey{
					bucket: bucket,
					class:  class,
				}]).To(Equal(0.0))
			}
		}
	})

	It("derives the bucket from the path, never from the response header", func() {
		recorder.Record(
			newRequest(http.MethodGet, "https://api.github.com/search/issues"),
			newResponse(http.StatusOK, map[string]string{"X-RateLimit-Resource": "core"}),
			nil,
		)
		calls := gatherCalls(registry)
		Expect(calls[seriesKey{bucket: "search", outcome: "success"}]).To(Equal(1.0))
		Expect(calls[seriesKey{bucket: "core", outcome: "success"}]).To(Equal(0.0))

		recorder.Record(
			newRequest(http.MethodGet, "https://api.github.com/repos/o/r"),
			newResponse(http.StatusOK, nil),
			nil,
		)
		recorder.Record(
			newRequest(http.MethodGet, "https://api.github.com/search/issues"),
			newResponse(http.StatusOK, map[string]string{"X-RateLimit-Resource": "core"}),
			nil,
		)
		calls = gatherCalls(registry)
		Expect(calls[seriesKey{bucket: "search", outcome: "success"}]).To(Equal(2.0))
		Expect(calls[seriesKey{bucket: "core", outcome: "success"}]).To(Equal(1.0))
	})

	It("counts a 429 through the wrapped transport as error and rate-limited", func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		DeferCleanup(server.Close)

		client := &http.Client{
			Transport: githubapimetrics.NewGitHubAPITransport(server.Client().Transport, recorder),
		}
		resp, err := client.Get(server.URL + "/repos/o/r")
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Body.Close()).To(Succeed())

		calls := gatherCalls(registry)
		Expect(calls[seriesKey{bucket: "core", outcome: "error"}]).To(Equal(1.0))
		rateLimited := gatherRateLimited(registry)
		Expect(rateLimited[seriesKey{
			bucket: "core",
			class:  githubapimetrics.GitHubAPIClassUnclassified,
		}]).To(Equal(1.0))
	})

	It("labels a primary rate limit with class primary", func() {
		recorder.Record(
			newRequest(http.MethodGet, "https://api.github.com/repos/o/r"),
			newResponseWithBody(
				http.StatusTooManyRequests,
				map[string]string{"X-RateLimit-Remaining": "0"},
				`{"message":"API rate limit exceeded"}`,
			),
			nil,
		)

		rateLimited := gatherRateLimited(registry)
		Expect(rateLimited[seriesKey{
			bucket: "core",
			class:  githubapimetrics.GitHubAPIClassPrimary,
		}]).To(Equal(1.0))
		Expect(rateLimited[seriesKey{
			bucket: "core",
			class:  githubapimetrics.GitHubAPIClassSecondary,
		}]).To(Equal(0.0))
		Expect(rateLimited[seriesKey{
			bucket: "core",
			class:  githubapimetrics.GitHubAPIClassUnclassified,
		}]).To(Equal(0.0))
	})

	It("labels a secondary rate limit with class secondary", func() {
		recorder.Record(
			newRequest(http.MethodGet, "https://api.github.com/repos/o/r"),
			newResponseWithBody(
				http.StatusTooManyRequests,
				map[string]string{"Retry-After": "1"},
				`{"message":"You have exceeded a secondary rate limit"}`,
			),
			nil,
		)

		rateLimited := gatherRateLimited(registry)
		Expect(rateLimited[seriesKey{
			bucket: "core",
			class:  githubapimetrics.GitHubAPIClassSecondary,
		}]).To(Equal(1.0))
		Expect(rateLimited[seriesKey{
			bucket: "core",
			class:  githubapimetrics.GitHubAPIClassPrimary,
		}]).To(Equal(0.0))
		Expect(rateLimited[seriesKey{
			bucket: "core",
			class:  githubapimetrics.GitHubAPIClassUnclassified,
		}]).To(Equal(0.0))
	})

	It("leaves the response body readable for the caller after classifying", func() {
		const body = `{"message":"API rate limit exceeded"}`
		resp := newResponseWithBody(
			http.StatusTooManyRequests,
			map[string]string{"X-RateLimit-Remaining": "0"},
			body,
		)
		recorder.Record(
			newRequest(http.MethodGet, "https://api.github.com/repos/o/r"),
			resp,
			nil,
		)

		read, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(read)).To(Equal(body))
		Expect(gatherRateLimited(registry)[seriesKey{
			bucket: "core",
			class:  githubapimetrics.GitHubAPIClassPrimary,
		}]).To(Equal(1.0))
	})

	It("counts requests sent through http.DefaultTransport after wrapping", func() {
		original := http.DefaultTransport
		http.DefaultTransport = githubapimetrics.NewGitHubAPITransport(
			original, recorder,
		)
		DeferCleanup(func() { http.DefaultTransport = original })

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		DeferCleanup(server.Close)

		resp, err := (&http.Client{}).Get(server.URL + "/repos/o/r")
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Body.Close()).To(Succeed())

		calls := gatherCalls(registry)
		Expect(calls[seriesKey{bucket: "core", outcome: "success"}]).To(Equal(1.0))
	})

	It("ignores a request whose host is not the GitHub API", func() {
		inner := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		})
		client := &http.Client{
			Transport: githubapimetrics.NewGitHubAPITransport(inner, recorder),
		}
		req := newRequest(http.MethodGet, "https://sentry.io/api/0/issues/")
		resp, err := client.Do(req)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Body.Close()).To(Succeed())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))

		calls := gatherCalls(registry)
		for key, value := range calls {
			Expect(value).To(Equal(0.0), "unexpected increment for %+v", key)
		}
	})

	It("classifies 403 responses by remaining quota or Retry-After", func() {
		recorder.Record(
			newRequest(http.MethodGet, "https://api.github.com/repos/o/r"),
			newResponse(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0"}),
			nil,
		)
		recorder.Record(
			newRequest(http.MethodGet, "https://api.github.com/repos/o/r"),
			newResponse(http.StatusForbidden, map[string]string{"Retry-After": "60"}),
			nil,
		)
		recorder.Record(
			newRequest(http.MethodGet, "https://api.github.com/repos/o/r"),
			newResponse(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "4999"}),
			nil,
		)

		calls := gatherCalls(registry)
		Expect(calls[seriesKey{bucket: "core", outcome: "error"}]).To(Equal(3.0))
		rateLimited := gatherRateLimited(registry)
		Expect(rateLimited[seriesKey{
			bucket: "core",
			class:  githubapimetrics.GitHubAPIClassPrimary,
		}]).To(Equal(1.0))
		Expect(rateLimited[seriesKey{
			bucket: "core",
			class:  githubapimetrics.GitHubAPIClassSecondary,
		}]).To(Equal(1.0))
		Expect(rateLimited[seriesKey{
			bucket: "core",
			class:  githubapimetrics.GitHubAPIClassUnclassified,
		}]).To(Equal(0.0))
	})

	It("counts a transport error as an error outcome", func() {
		recorder.Record(
			newRequest(http.MethodGet, "https://api.github.com/repos/o/r"),
			nil,
			errors.New("connection reset"),
		)
		calls := gatherCalls(registry)
		Expect(calls[seriesKey{bucket: "core", outcome: "error"}]).To(Equal(1.0))
	})

	It("emits only bounded labels with no secret-like values", func() {
		recorder.Record(
			newRequest(http.MethodGet, "https://api.github.com/repos/o/r"),
			newResponse(http.StatusOK, nil),
			nil,
		)
		families, err := registry.Gather()
		Expect(err).NotTo(HaveOccurred())

		allowedLabels := map[string]bool{
			"service": true, "credential": true, "bucket": true,
			"outcome": true, "class": true, "cluster": true,
		}
		allowedBucket := map[string]bool{"core": true, "search": true, "graphql": true}
		allowedOutcome := map[string]bool{"success": true, "error": true}
		allowedClass := map[string]bool{"primary": true, "secondary": true, "unclassified": true}
		credentialPattern := regexp.MustCompile(`^([0-9]+|pat|anonymous)$`)
		secretPattern := regexp.MustCompile(`BEGIN .*PRIVATE KEY|gh[ps]_[A-Za-z0-9]{20,}`)

		for _, family := range families {
			for _, metric := range family.GetMetric() {
				for _, pair := range metric.GetLabel() {
					name := pair.GetName()
					value := pair.GetValue()
					Expect(allowedLabels).To(HaveKey(name))
					Expect(value).NotTo(MatchRegexp(secretPattern.String()))
					switch name {
					case "credential":
						Expect(value).To(MatchRegexp(credentialPattern.String()))
					case "bucket":
						Expect(allowedBucket).To(HaveKey(value))
					case "outcome":
						Expect(allowedOutcome).To(HaveKey(value))
					case "class":
						Expect(allowedClass).To(HaveKey(value))
					}
				}
			}
		}
	})
})

var _ = Describe("GitHubAPI helpers", func() {
	It("handles nil requests and responses safely", func() {
		Expect(githubapimetrics.IsGitHubAPIRequest(nil)).To(BeFalse())
		Expect(githubapimetrics.IsGitHubRateLimited(nil)).To(BeFalse())
		Expect(githubapimetrics.GitHubAPIBucket(nil)).To(Equal(
			githubapimetrics.GitHubAPIBucketCore,
		))
	})

	It("derives graphql and search buckets from the path", func() {
		Expect(githubapimetrics.GitHubAPIBucket(
			newRequest(http.MethodPost, "https://api.github.com/graphql"),
		)).To(Equal(githubapimetrics.GitHubAPIBucketGraphQL))
		Expect(githubapimetrics.GitHubAPIBucket(
			newRequest(http.MethodPost, "https://ghes.example.com/api/graphql"),
		)).To(Equal(githubapimetrics.GitHubAPIBucketGraphQL))
		Expect(githubapimetrics.GitHubAPIBucket(
			newRequest(http.MethodGet, "https://ghes.example.com/api/v3/search/issues"),
		)).To(Equal(githubapimetrics.GitHubAPIBucketSearch))
	})

	It("accepts loopback and Enterprise paths as GitHub API requests", func() {
		Expect(githubapimetrics.IsGitHubAPIRequest(
			newRequest(http.MethodGet, "http://127.0.0.1:8080/repos/o/r"),
		)).To(BeTrue())
		Expect(githubapimetrics.IsGitHubAPIRequest(
			newRequest(http.MethodGet, "http://localhost/repos/o/r"),
		)).To(BeTrue())
		Expect(githubapimetrics.IsGitHubAPIRequest(
			newRequest(http.MethodGet, "http://[::1]/repos/o/r"),
		)).To(BeTrue())
		Expect(githubapimetrics.IsGitHubAPIRequest(
			newRequest(http.MethodGet, "https://ghes.example.com/api/v3/repos/o/r"),
		)).To(BeTrue())
		Expect(githubapimetrics.IsGitHubAPIRequest(
			newRequest(http.MethodPost, "https://ghes.example.com/api/graphql"),
		)).To(BeTrue())
		Expect(githubapimetrics.IsGitHubAPIRequest(
			newRequest(http.MethodGet, "https://sentry.io/api/0/issues/"),
		)).To(BeFalse())
	})

	It("returns inner unchanged when the recorder is nil", func() {
		inner := &stubTransport{}
		Expect(githubapimetrics.NewGitHubAPITransport(inner, nil)).To(BeIdenticalTo(inner))
	})

	It("falls back to http.DefaultTransport when inner is nil", func() {
		registry := prometheus.NewRegistry()
		recorder := githubapimetrics.NewGitHubAPIRecorder(registry, defaultLabels)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		DeferCleanup(server.Close)

		client := &http.Client{
			Transport: githubapimetrics.NewGitHubAPITransport(nil, recorder),
		}
		resp, err := client.Get(server.URL + "/repos/o/r")
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Body.Close()).To(Succeed())

		calls := gatherCalls(registry)
		Expect(calls[seriesKey{bucket: "core", outcome: "success"}]).To(Equal(1.0))
	})
})

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type stubTransport struct{}

func (s *stubTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    req,
	}, nil
}
