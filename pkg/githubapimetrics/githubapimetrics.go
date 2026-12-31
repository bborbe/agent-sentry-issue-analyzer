// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package githubapimetrics counts GitHub API round trips and rate-limit
// rejections as Prometheus counters, labelled by calling service, credential
// (App id), rate-limit bucket, outcome or class, and cluster.
package githubapimetrics

import (
	"bytes"
	"io"
	"net/http"
	"strings"

	libhttp "github.com/bborbe/http"
	"github.com/prometheus/client_golang/prometheus"
)

// GitHub rate-limit buckets. Each is an independent quota: core is the
// installation token's hourly budget, search is 30/min, graphql is metered in
// points.
const (
	// GitHubAPIBucketCore is the core REST API bucket.
	GitHubAPIBucketCore = "core"
	// GitHubAPIBucketSearch is the search API bucket.
	GitHubAPIBucketSearch = "search"
	// GitHubAPIBucketGraphQL is the GraphQL API bucket.
	GitHubAPIBucketGraphQL = "graphql"
)

// Rate-limit class values reported on github_api_rate_limited_total. The class
// is read from the response with the shared bborbe/http classifier;
// unclassified is the fallback when the response carries no recognizable limit
// signal.
const (
	// GitHubAPIClassPrimary is primary-quota exhaustion.
	GitHubAPIClassPrimary = "primary"
	// GitHubAPIClassSecondary is secondary rate limiting.
	GitHubAPIClassSecondary = "secondary"
	// GitHubAPIClassUnclassified is a 429 with no recognizable limit signal.
	GitHubAPIClassUnclassified = "unclassified"
)

const (
	githubAPIOutcomeSuccess = "success"
	githubAPIOutcomeError   = "error"
)

var (
	githubAPIBuckets  = []string{GitHubAPIBucketCore, GitHubAPIBucketSearch, GitHubAPIBucketGraphQL}
	githubAPIOutcomes = []string{githubAPIOutcomeSuccess, githubAPIOutcomeError}
	githubAPIClasses  = []string{
		GitHubAPIClassPrimary,
		GitHubAPIClassSecondary,
		GitHubAPIClassUnclassified,
	}
)

// GitHubAPILabels are the per-process label values stamped on every GitHub API
// counter. Credential carries the App id (or the literal "pat"), never a token.
type GitHubAPILabels struct {
	Service    string
	Credential string
	Cluster    string
}

// GitHubAPIRecorder counts one GitHub API round trip.
//
//go:generate go run github.com/maxbrunsfeld/counterfeiter/v6@v6.12.2 -o mocks/github_api_recorder.go --fake-name GitHubAPIRecorder . GitHubAPIRecorder
type GitHubAPIRecorder interface {
	// Record counts the round trip of req. resp is nil and err non-nil on a
	// transport error.
	Record(req *http.Request, resp *http.Response, err error)
	// AddCalls adds delta to the call counter for bucket/outcome. A run-once
	// process uses it to carry the value a previous run already pushed, so the
	// pushed series stays cumulative across runs.
	AddCalls(bucket string, outcome string, delta float64)
	// AddRateLimited adds delta to the rate-limited counter for bucket/class.
	AddRateLimited(bucket string, class string, delta float64)
}

// NewGitHubAPIRecorder returns a recorder that registers both counters on reg
// and stamps labels on every count. Every bounded label combination is
// pre-initialised to zero so rate() and absent() queries see the series before
// the first call of that kind.
func NewGitHubAPIRecorder(
	reg prometheus.Registerer,
	labels GitHubAPILabels,
) GitHubAPIRecorder {
	callsTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "github_api_calls_total",
		Help: "GitHub API calls by calling service, credential (App id), rate-limit bucket derived from the request path, outcome and cluster.",
	}, []string{"service", "credential", "bucket", "outcome", "cluster"})
	rateLimitedTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "github_api_rate_limited_total",
		Help: "GitHub API responses that were rate limited (429, or 403 with exhausted quota or Retry-After), by calling service, credential, bucket, class and cluster.",
	}, []string{"service", "credential", "bucket", "class", "cluster"})
	reg.MustRegister(callsTotal, rateLimitedTotal)

	for _, bucket := range githubAPIBuckets {
		for _, outcome := range githubAPIOutcomes {
			callsTotal.WithLabelValues(
				labels.Service, labels.Credential, bucket, outcome, labels.Cluster,
			).Add(0)
		}
		for _, class := range githubAPIClasses {
			rateLimitedTotal.WithLabelValues(
				labels.Service, labels.Credential, bucket, class, labels.Cluster,
			).Add(0)
		}
	}
	return &githubAPIRecorder{
		labels:           labels,
		callsTotal:       callsTotal,
		rateLimitedTotal: rateLimitedTotal,
	}
}

type githubAPIRecorder struct {
	labels           GitHubAPILabels
	callsTotal       *prometheus.CounterVec
	rateLimitedTotal *prometheus.CounterVec
}

func (r *githubAPIRecorder) AddCalls(bucket string, outcome string, delta float64) {
	r.callsTotal.WithLabelValues(
		r.labels.Service, r.labels.Credential, bucket, outcome, r.labels.Cluster,
	).Add(delta)
}

func (r *githubAPIRecorder) AddRateLimited(bucket string, class string, delta float64) {
	r.rateLimitedTotal.WithLabelValues(
		r.labels.Service, r.labels.Credential, bucket, class, r.labels.Cluster,
	).Add(delta)
}

func (r *githubAPIRecorder) Record(req *http.Request, resp *http.Response, err error) {
	if !IsGitHubAPIRequest(req) {
		return
	}
	bucket := GitHubAPIBucket(req)
	outcome := githubAPIOutcomeSuccess
	if err != nil || resp == nil || resp.StatusCode >= http.StatusBadRequest {
		outcome = githubAPIOutcomeError
	}
	r.callsTotal.WithLabelValues(
		r.labels.Service, r.labels.Credential, bucket, outcome, r.labels.Cluster,
	).Inc()
	if err == nil && IsGitHubRateLimited(resp) {
		r.rateLimitedTotal.WithLabelValues(
			r.labels.Service,
			r.labels.Credential,
			bucket,
			rateLimitClass(resp),
			r.labels.Cluster,
		).Inc()
	}
}

// rateLimitClass classifies resp with the shared GitHub rate-limit rule
// (bborbe/http ClassifyRateLimitResponse). The response body is read into a
// copy and restored so the caller still reads the full body.
func rateLimitClass(resp *http.Response) string {
	switch libhttp.ClassifyRateLimitResponse(resp, readAndRestoreBody(resp)) {
	case libhttp.RateLimitClassPrimary:
		return GitHubAPIClassPrimary
	case libhttp.RateLimitClassSecondary:
		return GitHubAPIClassSecondary
	default:
		return GitHubAPIClassUnclassified
	}
}

// readAndRestoreBody reads resp.Body to EOF and replaces it with a fresh
// reader over the same bytes, so the caller still reads the full body.
func readAndRestoreBody(resp *http.Response) []byte {
	if resp == nil || resp.Body == nil {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	return body
}

// IsGitHubAPIRequest reports whether req targets the GitHub API and so spends
// quota. Redirect hops to other hosts (e.g. blob storage) share the transport
// but spend no GitHub quota and are not counted. Loopback hosts are accepted so
// the httptest-driven integration tests exercise the same counting path; a
// production redirect never targets loopback.
func IsGitHubAPIRequest(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	switch req.URL.Hostname() {
	case "api.github.com", "localhost", "127.0.0.1", "::1":
		return true
	}
	// GitHub Enterprise Server serves the API under /api/v3 and /api/graphql.
	return strings.HasPrefix(req.URL.Path, "/api/v3/") || req.URL.Path == "/api/graphql"
}

// GitHubAPIBucket derives the rate-limit bucket from the request path. It never
// reads a response: the response's X-RateLimit headers describe whichever
// bucket answered, which is how a search response once masqueraded as core.
func GitHubAPIBucket(req *http.Request) string {
	if req == nil || req.URL == nil {
		return GitHubAPIBucketCore
	}
	path := strings.TrimPrefix(req.URL.Path, "/api/v3")
	switch {
	case strings.HasPrefix(path, "/search/"):
		return GitHubAPIBucketSearch
	case path == "/graphql" || req.URL.Path == "/api/graphql":
		return GitHubAPIBucketGraphQL
	default:
		return GitHubAPIBucketCore
	}
}

// IsGitHubRateLimited reports whether resp is a rate-limit rejection: a 429,
// or a 403 carrying an exhausted X-RateLimit-Remaining or a Retry-After.
func IsGitHubRateLimited(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return true
	case http.StatusForbidden:
		return resp.Header.Get("X-RateLimit-Remaining") == "0" ||
			resp.Header.Get("Retry-After") != ""
	default:
		return false
	}
}

// gitHubAPITransport records one GitHub API round trip per request. It wraps
// the client's existing transport so redirects and the client's own semantics
// are preserved. A nil recorder is a no-op.
type gitHubAPITransport struct {
	inner    http.RoundTripper
	recorder GitHubAPIRecorder
}

func (t *gitHubAPITransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.inner.RoundTrip(req)
	if t.recorder != nil {
		t.recorder.Record(req, resp, err)
	}
	return resp, err
}

// NewGitHubAPITransport returns inner wrapped with recorder. When recorder is
// nil it returns inner unchanged, so paths that do not push metrics pass nil.
// When inner is nil it falls back to http.DefaultTransport.
func NewGitHubAPITransport(
	inner http.RoundTripper,
	recorder GitHubAPIRecorder,
) http.RoundTripper {
	if recorder == nil {
		return inner
	}
	if inner == nil {
		inner = http.DefaultTransport
	}
	return &gitHubAPITransport{inner: inner, recorder: recorder}
}
