package server

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-acme/lego/v4/acme"
	"github.com/stretchr/testify/assert"
)

func TestIdentifyFailedDomains(t *testing.T) {
	domains := []string{"a.example.com", "b.example.com"}
	failB := func(domain string) error {
		if domain == "b.example.com" {
			return errors.New("does not route here")
		}
		return nil
	}
	failAll := func(domain string) error { return errors.New("does not route here") }
	passAll := func(domain string) error { return nil }

	tests := []struct {
		name      string
		err       error
		domains   []string
		preflight func(string) error
		expected  []string
	}{
		{
			name:      "per-domain error lines take precedence over probing",
			err:       fmt.Errorf("error: one or more domains had a problem:\na.example.com: acme: dns problem"),
			domains:   domains,
			preflight: failB,
			expected:  []string{"a.example.com"},
		},
		{
			name: "challenge-stage failure lines take precedence over probing",
			err: challengeStageError(map[string]error{
				"b.example.com": errors.New("acme: error: 403 :: urn:ietf:params:acme:error:unauthorized :: Invalid response"),
			}),
			domains:   domains,
			preflight: failAll,
			expected:  []string{"b.example.com"},
		},
		{
			name:      "probe names the culprit when the error does not",
			err:       errors.New("acme: internal error"),
			domains:   domains,
			preflight: failB,
			expected:  []string{"b.example.com"},
		},
		{
			name:      "everything passes probing: the whole batch is held",
			err:       errors.New("acme: internal error"),
			domains:   domains,
			preflight: passAll,
			expected:  domains,
		},
		{
			name:     "no probe available: the whole batch is held",
			err:      errors.New("acme: internal error"),
			domains:  domains,
			expected: domains,
		},
		{
			name:      "wildcard members are never probed",
			err:       errors.New("acme: internal error"),
			domains:   []string{"*.example.com", "a.example.com"},
			preflight: failAll,
			expected:  []string{"a.example.com"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, identifyFailedDomains(tt.err, tt.domains, tt.preflight, nil))
		})
	}
}

// challengeStageError reproduces lego's challenge-stage failure set
// (challenge/resolver/errors.go, obtainError): one "[<domain>] <cause>" line
// per failed authorization, sorted, and an Unwrap that returns the causes
// without their domains. The type is unexported, so the shape is copied.
type challengeStageError map[string]error

func (e challengeStageError) Error() string {
	domains := make([]string, 0, len(e))
	for domain := range e {
		domains = append(domains, domain)
	}
	sort.Strings(domains)

	var b strings.Builder
	b.WriteString("error: one or more domains had a problem:\n")
	for _, domain := range domains {
		fmt.Fprintf(&b, "[%s] %s\n", domain, e[domain])
	}
	return b.String()
}

func (e challengeStageError) Unwrap() []error {
	causes := make([]error, 0, len(e))
	for _, cause := range e {
		causes = append(causes, cause)
	}
	return causes
}

func TestFailedDomainsFromError(t *testing.T) {
	domains := []string{"a.example.com", "b.example.com", "*.example.com"}
	unauthorized := &acme.ProblemDetails{
		Type:       "urn:ietf:params:acme:error:unauthorized",
		Detail:     "Invalid response from http://b.example.com/.well-known/acme-challenge/x: 404",
		HTTPStatus: 403,
	}

	tests := []struct {
		name     string
		err      error
		domains  []string
		expected []string
	}{
		{
			name:     "finalize-stage line",
			err:      errors.New("error: one or more domains had a problem:\na.example.com: acme: dns problem"),
			domains:  domains,
			expected: []string{"a.example.com"},
		},
		{
			name: "challenge-stage HTTP-01 validation failure",
			err: challengeStageError{
				"b.example.com": fmt.Errorf("invalid challenge: %w", unauthorized),
			},
			domains:  domains,
			expected: []string{"b.example.com"},
		},
		{
			name: "challenge-stage cause that repeats the domain prefix",
			err: challengeStageError{
				"a.example.com": errors.New("[a.example.com] acme: could not determine solvers"),
			},
			domains:  domains,
			expected: []string{"a.example.com"},
		},
		{
			name: "challenge-stage wildcard authorization",
			err: challengeStageError{
				"*.example.com": errors.New("[*.example.com] acme: error presenting token: no TXT record"),
			},
			domains:  domains,
			expected: []string{"*.example.com"},
		},
		{
			name: "challenge-stage set naming several members",
			err: challengeStageError{
				"a.example.com": errors.New("acme: error: 400 :: urn:ietf:params:acme:error:dns :: NXDOMAIN"),
				"b.example.com": fmt.Errorf("invalid challenge: %w", unauthorized),
			},
			domains:  domains,
			expected: []string{"a.example.com", "b.example.com"},
		},
		{
			name: "challenge-stage set wrapped the way obtainCertificateAt wraps",
			err: fmt.Errorf("DNS-01 issuance failed for %v: %w", domains, challengeStageError{
				"b.example.com": errors.New("acme: error presenting token: provider refused"),
			}),
			domains:  domains,
			expected: []string{"b.example.com"},
		},
		{
			name: "a bracketed name must match a member exactly",
			err: challengeStageError{
				"xa.example.com": errors.New("acme: error presenting token"),
			},
			domains:  domains,
			expected: []string{},
		},
		{
			name:     "a bracketed name mid-line is not a failure line",
			err:      errors.New("acme: error: 500 :: retrying [a.example.com] later"),
			domains:  domains,
			expected: []string{},
		},
		{
			name: "new-order rejection names the member in a subproblem",
			err: fmt.Errorf("acme: error creating order: %w", &acme.ProblemDetails{
				Type:       "urn:ietf:params:acme:error:rejectedIdentifier",
				Detail:     "Error creating new order :: Cannot issue for one identifier",
				HTTPStatus: 400,
				SubProblems: []acme.SubProblem{{
					Type:       "urn:ietf:params:acme:error:rejectedIdentifier",
					Detail:     "Domain name is on a blocklist",
					Identifier: acme.Identifier{Type: "dns", Value: "b.example.com"},
				}},
			}),
			domains:  domains,
			expected: []string{"b.example.com"},
		},
		{
			name: "subproblem naming a wildcard's base matches the wildcard member",
			err: &acme.ProblemDetails{
				Type:       "urn:ietf:params:acme:error:rejectedIdentifier",
				HTTPStatus: 400,
				SubProblems: []acme.SubProblem{{
					Identifier: acme.Identifier{Type: "dns", Value: "example.com"},
				}},
			},
			domains:  []string{"*.example.com", "a.example.com"},
			expected: []string{"*.example.com"},
		},
		{
			name: "subproblems inside a per-domain set are found",
			err: errors.Join(
				errors.New("dial tcp: i/o timeout"),
				&acme.ProblemDetails{
					Type:        "urn:ietf:params:acme:error:malformed",
					HTTPStatus:  400,
					SubProblems: []acme.SubProblem{{Identifier: acme.Identifier{Type: "dns", Value: "a.example.com"}}},
				},
			),
			domains:  domains,
			expected: []string{"a.example.com"},
		},
		{
			name: "subproblem naming a host outside the order blames nothing",
			err: &acme.ProblemDetails{
				Type:        "urn:ietf:params:acme:error:rejectedIdentifier",
				HTTPStatus:  400,
				SubProblems: []acme.SubProblem{{Identifier: acme.Identifier{Type: "dns", Value: "unrelated.net"}}},
			},
			domains:  domains,
			expected: []string{},
		},
		{
			name:     "an error naming nothing",
			err:      errors.New("acme: internal error"),
			domains:  domains,
			expected: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, failedDomainsFromError(tt.err, tt.domains))
		})
	}
}

// testRetryAt is an advertised retry time inside maxRateLimitHold, and
// testRetryText the way Boulder writes it in a problem's detail.
var (
	testRetryAt   = time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	testRetryText = "retry after " + testRetryAt.Format("2006-01-02 15:04:05") + " UTC"
)

// rateLimitedProblem builds the error an ACME server returns when it rejects
// new-order with urn:ietf:params:acme:error:rateLimited.
func rateLimitedProblem(detail string) *acme.ProblemDetails {
	return &acme.ProblemDetails{
		Type:       acmeRateLimitedProblem,
		Detail:     detail,
		HTTPStatus: 429,
	}
}

// emptyMultiError is a multi-error with no members, which errors.Join cannot build.
type emptyMultiError struct{}

func (emptyMultiError) Error() string   { return "no members" }
func (emptyMultiError) Unwrap() []error { return nil }

// rateLimitedResponse builds the error lego returns for a 429 rateLimited
// response, carrying the response's Retry-After header.
func rateLimitedResponse(detail, retryAfter string) *acme.RateLimitedError {
	return &acme.RateLimitedError{ProblemDetails: rateLimitedProblem(detail), RetryAfter: retryAfter}
}

func TestParseRateLimited(t *testing.T) {
	boulderUTC := time.Date(2026, 8, 21, 6, 0, 0, 0, time.UTC)
	now := time.Date(2026, 8, 21, 5, 0, 0, 0, time.UTC)
	textRetry := `too many failed authorizations (5) for "example.com", retry after 2026-08-21 06:00:00 UTC: see docs`

	tests := []struct {
		name        string
		err         error
		ok          bool
		identifiers []string
		retryAfter  time.Time
	}{
		{
			name: "failed authorizations limit names the identifier and retry time",
			err: rateLimitedProblem(`too many failed authorizations (5) for "example.com" in the last 1h0m0s, ` +
				`retry after 2026-08-21 06:00:00 UTC: see https://letsencrypt.org/docs/rate-limits/`),
			ok:          true,
			identifiers: []string{"example.com"},
			retryAfter:  boulderUTC,
		},
		{
			name:        "RFC3339 retry timestamp",
			err:         rateLimitedProblem(`too many failed authorizations (5) for "app.example.com", retry after 2026-08-21T06:00:00Z: see docs`),
			ok:          true,
			identifiers: []string{"app.example.com"},
			retryAfter:  boulderUTC,
		},
		{
			name: "subproblem identifiers are collected",
			err: &acme.ProblemDetails{
				Type:       acmeRateLimitedProblem,
				Detail:     "rate limited",
				HTTPStatus: 429,
				SubProblems: []acme.SubProblem{
					{Identifier: acme.Identifier{Type: "dns", Value: "a.example.com"}},
					{Identifier: acme.Identifier{Type: "dns", Value: "b.example.com"}},
				},
			},
			ok:          true,
			identifiers: []string{"a.example.com", "b.example.com"},
		},
		{
			name:        "quoted non-hostnames are ignored",
			err:         rateLimitedProblem(`too many requests, see "https://letsencrypt.org/docs" or "the docs"`),
			ok:          true,
			identifiers: nil,
		},
		{
			name:        "account-level limit names nothing",
			err:         rateLimitedProblem(`too many new orders recently: see https://letsencrypt.org/docs/rate-limits/`),
			ok:          true,
			identifiers: nil,
		},
		{
			name: "wrapped the way obtainCertificateAt wraps still parses",
			err: fmt.Errorf("DNS-01 issuance failed for %v: %w", []string{"example.com"},
				rateLimitedProblem(`too many failed authorizations (5) for "example.com", retry after 2026-08-21 06:00:00 UTC: see docs`)),
			ok:          true,
			identifiers: []string{"example.com"},
			retryAfter:  boulderUTC,
		},
		{
			name:        "delta-seconds Retry-After header wins over the detail text",
			err:         rateLimitedResponse(textRetry, "7200"),
			ok:          true,
			identifiers: []string{"example.com"},
			retryAfter:  now.Add(2 * time.Hour),
		},
		{
			name:        "HTTP-date Retry-After header wins over the detail text",
			err:         rateLimitedResponse(textRetry, "Fri, 21 Aug 2026 08:30:00 GMT"),
			ok:          true,
			identifiers: []string{"example.com"},
			retryAfter:  time.Date(2026, 8, 21, 8, 30, 0, 0, time.UTC),
		},
		{
			name:        "Retry-After header alone sets the retry time",
			err:         rateLimitedResponse(`too many new orders recently: see docs`, "60"),
			ok:          true,
			identifiers: nil,
			retryAfter:  now.Add(time.Minute),
		},
		{
			name:        "Retry-After header wrapped the way obtainCertificateAt wraps",
			err:         fmt.Errorf("DNS-01 issuance failed for %v: %w", []string{"example.com"}, rateLimitedResponse(textRetry, "7200")),
			ok:          true,
			identifiers: []string{"example.com"},
			retryAfter:  now.Add(2 * time.Hour),
		},
		{
			name:        "delta-seconds past 32 bits clamps to the longest hold",
			err:         rateLimitedResponse(`too many new orders recently: see docs`, "4294967296"),
			ok:          true,
			identifiers: nil,
			retryAfter:  now.Add(maxRateLimitHold),
		},
		{
			name:        "delta-seconds past 64 bits clamps to the longest hold",
			err:         rateLimitedResponse(`too many new orders recently: see docs`, "99999999999999999999999"),
			ok:          true,
			identifiers: nil,
			retryAfter:  now.Add(maxRateLimitHold),
		},
		{
			name:        "malformed Retry-After header falls back to the detail text",
			err:         rateLimitedResponse(textRetry, "soon"),
			ok:          true,
			identifiers: []string{"example.com"},
			retryAfter:  boulderUTC,
		},
		{
			name:        "negative delta-seconds is malformed and falls back to the detail text",
			err:         rateLimitedResponse(textRetry, "-30"),
			ok:          true,
			identifiers: []string{"example.com"},
			retryAfter:  boulderUTC,
		},
		{
			name:        "a detail stamp no layout reads leaves no retry time",
			err:         rateLimitedProblem(`too many new orders, retry after 2026-13-45 99:99:99 UTC: see docs`),
			ok:          true,
			identifiers: nil,
		},
		{
			name:        "malformed Retry-After header and no detail time leave no retry time",
			err:         rateLimitedResponse(`too many new orders recently: see docs`, "soon"),
			ok:          true,
			identifiers: nil,
		},
		{
			name:        "empty Retry-After header falls back to the detail text",
			err:         rateLimitedResponse(textRetry, ""),
			ok:          true,
			identifiers: []string{"example.com"},
			retryAfter:  boulderUTC,
		},
		{
			name: "the latest retry wins across a header member and a text member",
			err: errors.Join(
				rateLimitedResponse(`too many failed authorizations (5) for "a.example.com": see docs`, "10800"),
				rateLimitedProblem(`too many failed authorizations (5) for "b.example.com", retry after 2026-08-21 07:00:00 UTC: see docs`),
			),
			ok:          true,
			identifiers: []string{"a.example.com", "b.example.com"},
			retryAfter:  now.Add(3 * time.Hour),
		},
		{
			name: "a header member beside another problem type is not a rate limit",
			err: errors.Join(
				rateLimitedResponse(textRetry, "60"),
				&acme.ProblemDetails{Type: "urn:ietf:params:acme:error:dns", Detail: "NXDOMAIN", HTTPStatus: 400},
			),
			ok: false,
		},
		{
			name: "per-domain failures that are all rate limits merge their names and take the latest retry",
			err: errors.Join(
				rateLimitedProblem(`too many failed authorizations (5) for "b.example.com", retry after 2026-08-21 07:00:00 UTC: see docs`),
				rateLimitedProblem(`too many failed authorizations (5) for "a.example.com", retry after 2026-08-21 06:00:00 UTC: see docs`),
			),
			ok:          true,
			identifiers: []string{"a.example.com", "b.example.com"},
			retryAfter:  boulderUTC.Add(time.Hour),
		},
		{
			name: "the latest retry wins whichever member advertises it",
			err: errors.Join(
				rateLimitedProblem(`too many failed authorizations (5) for "a.example.com", retry after 2026-08-21 07:00:00 UTC: see docs`),
				rateLimitedProblem(`too many failed authorizations (5) for "b.example.com", retry after 2026-08-21 06:00:00 UTC: see docs`),
			),
			ok:          true,
			identifiers: []string{"a.example.com", "b.example.com"},
			retryAfter:  boulderUTC.Add(time.Hour),
		},
		{
			name: "a name several members blame is listed once",
			err: errors.Join(
				rateLimitedProblem(`too many failed authorizations (5) for "example.com": see docs`),
				rateLimitedProblem(`too many new orders for "example.com": see docs`),
			),
			ok:          true,
			identifiers: []string{"example.com"},
		},
		{
			name: "an empty per-domain failure set is not an account-level rate limit",
			err:  emptyMultiError{},
			ok:   false,
		},
		{
			name: "a rate limit beside another problem type is not a rate limit (rate limit first)",
			err: errors.Join(
				rateLimitedProblem(`too many failed authorizations (5) for "a.example.com": see docs`),
				&acme.ProblemDetails{Type: "urn:ietf:params:acme:error:dns", Detail: `no TXT record for "b.example.com"`, HTTPStatus: 400},
			),
			ok: false,
		},
		{
			name: "a rate limit beside another problem type is not a rate limit (rate limit last)",
			err: errors.Join(
				&acme.ProblemDetails{Type: "urn:ietf:params:acme:error:dns", Detail: `no TXT record for "b.example.com"`, HTTPStatus: 400},
				rateLimitedProblem(`too many failed authorizations (5) for "a.example.com": see docs`),
			),
			ok: false,
		},
		{
			name: "a rate limit beside a plain error is not a rate limit",
			err: errors.Join(
				rateLimitedProblem(`too many failed authorizations (5) for "a.example.com": see docs`),
				errors.New("dial tcp: i/o timeout"),
			),
			ok: false,
		},
		{
			name: "other problem types are not rate limits",
			err: &acme.ProblemDetails{
				Type:       "urn:ietf:params:acme:error:unauthorized",
				Detail:     `unauthorized for "example.com"`,
				HTTPStatus: 403,
			},
			ok: false,
		},
		{
			name: "plain errors are not rate limits",
			err:  errors.New("acme: internal error"),
			ok:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limit, ok := parseRateLimitedAt(tt.err, now)
			assert.Equal(t, tt.ok, ok)
			if !tt.ok {
				return
			}
			assert.Equal(t, tt.identifiers, limit.identifiers)
			if tt.retryAfter.IsZero() {
				assert.True(t, limit.retryAfter.IsZero(), "expected no retry time, got %v", limit.retryAfter)
			} else {
				assert.True(t, tt.retryAfter.Equal(limit.retryAfter),
					"expected retry after %v, got %v", tt.retryAfter, limit.retryAfter)
			}
		})
	}
}

func TestRateLimitedDomains(t *testing.T) {
	tests := []struct {
		name        string
		identifiers []string
		domains     []string
		expected    []string
	}{
		{
			name:        "exact member match",
			identifiers: []string{"b.example.com"},
			domains:     []string{"a.example.com", "b.example.com"},
			expected:    []string{"b.example.com"},
		},
		{
			name:        "wildcard member matched via its authorization name",
			identifiers: []string{"example.com"},
			domains:     []string{"*.example.com", "app.other.com"},
			expected:    []string{"*.example.com"},
		},
		{
			name:        "registered-domain fallback blames every member under it",
			identifiers: []string{"example.com"},
			domains:     []string{"a.example.com", "b.example.com", "app.other.com"},
			expected:    []string{"a.example.com", "b.example.com"},
		},
		{
			name:        "exact match suppresses the registered-domain fallback",
			identifiers: []string{"a.example.com"},
			domains:     []string{"a.example.com", "www.a.example.com"},
			expected:    []string{"a.example.com"},
		},
		{
			name:        "nothing matches",
			identifiers: []string{"unrelated.net"},
			domains:     []string{"a.example.com"},
			expected:    []string{},
		},
		{
			name:        "no identifiers",
			identifiers: nil,
			domains:     []string{"a.example.com"},
			expected:    []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limit := acmeRateLimit{identifiers: tt.identifiers}
			assert.Equal(t, tt.expected, rateLimitedDomains(limit, tt.domains))
		})
	}
}
