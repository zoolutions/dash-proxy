package server

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-acme/lego/v4/acme"
)

// Attribution of failed ACME orders to the domains that caused them, shared by
// the dynamic issuer, the background renewer, and the handshake batch guard.

// maxConcurrentProbes bounds parallel pre-flight probes. Each probe can take
// up to preflightTimeout, so a serial sweep over a large batch would block an
// issuance slot (or a waiting handshake) for minutes; concurrency keeps the
// worst case to a few probe timeouts.
const maxConcurrentProbes = 16

// identifyFailedDomains names the domains responsible for a failed order:
// lego's per-domain error lines when present, a pre-flight probe of each
// member otherwise, and the whole set when neither can tell — an
// unattributable failure holds the entire batch on the quarantine ladder so
// retries back off instead of looping against ACME rate limits.
func identifyFailedDomains(err error, domains []string, preflight func(string) error, unprobeable func(string) bool) []string {
	if failed := failedDomainsFromError(err, domains); len(failed) > 0 {
		return failed
	}

	if failed, _ := probeDomains(domains, preflight, unprobeable); len(failed) > 0 {
		return failed
	}

	return domains
}

// probeDomains runs the pre-flight probe over a set of domains with bounded
// concurrency and returns the ones that failed, in input order, with each
// failure's error. A nil probe reports nothing.
//
// Domains the probe cannot speak for are skipped rather than failed: a
// wildcard, which has no name to answer on, and anything unprobeable reports
// — in practice a zone with a DNS-01 provider, whose order never depends on
// where the domain points. Probing those and holding them back on failure
// would punish exactly the case DNS-01 exists to make safe: issuing a
// certificate before a DNS cutover.
func probeDomains(domains []string, preflight func(string) error, unprobeable func(string) bool) ([]string, map[string]error) {
	if preflight == nil {
		return nil, nil
	}

	errs := make([]error, len(domains))
	sem := make(chan struct{}, maxConcurrentProbes)
	var wg sync.WaitGroup
	for idx, domain := range domains {
		if strings.HasPrefix(domain, "*.") || (unprobeable != nil && unprobeable(domain)) {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, domain string) {
			defer wg.Done()
			defer func() { <-sem }()
			errs[idx] = preflight(domain)
		}(idx, domain)
	}
	wg.Wait()

	failed := []string{}
	failures := map[string]error{}
	for idx, domain := range domains {
		if errs[idx] != nil {
			failed = append(failed, domain)
			failures[domain] = errs[idx]
		}
	}
	return failed, failures
}

// acmeRateLimitedProblem is the RFC 8555 problem type an ACME server returns
// when a request exceeds a rate limit. lego's own namespace constant is
// unexported, so it is spelled out here.
const acmeRateLimitedProblem = "urn:ietf:params:acme:error:rateLimited"

// rateLimitHoldMargin pads an advertised retry time so the first retry after
// release cannot race the tail of the limit window.
const rateLimitHoldMargin = time.Minute

// acmeRateLimit is a parsed urn:ietf:params:acme:error:rateLimited rejection.
type acmeRateLimit struct {
	identifiers []string  // names the server attributes the limit to
	retryAfter  time.Time // zero when none was advertised or parseable
}

var (
	// Boulder's per-identifier limit messages quote the throttled name, e.g.
	// `too many failed authorizations (5) for "example.com"`.
	quotedNamePattern = regexp.MustCompile(`"([^"]+)"`)

	// Boulder embeds the earliest permitted retry in the detail text ("retry
	// after 2026-08-21 06:00:00 UTC" or an RFC3339 stamp). lego carries the
	// Retry-After header on *acme.RateLimitedError, which is preferred; the
	// text is the fallback when the header is missing or unparseable.
	retryAfterPattern = regexp.MustCompile(
		`retry after ([0-9]{4}-[0-9]{2}-[0-9]{2}[T ][0-9]{2}:[0-9]{2}:[0-9]{2}(?:Z|[+-][0-9]{2}:[0-9]{2}| [A-Z]{1,5})?)`)
)

var retryAfterLayouts = []string{
	"2006-01-02 15:04:05 MST",
	time.RFC3339,
	"2006-01-02 15:04:05",
}

// rateLimitRejection is one rateLimited problem and the Retry-After header
// its response carried, empty when lego did not keep one.
type rateLimitRejection struct {
	details    *acme.ProblemDetails
	retryAfter string
}

// parseRateLimited recognizes an ACME rateLimited rejection anywhere in an
// error chain and extracts the identifiers it names — subproblem identifiers
// plus quoted hostnames in the detail text — and the latest advertised retry
// time. A per-domain failure set counts only when every member is a rate
// limit; a mixed set takes the attribution ladder instead.
func parseRateLimited(err error) (acmeRateLimit, bool) {
	return parseRateLimitedAt(err, time.Now())
}

// parseRateLimitedAt is parseRateLimited with the clock a delta-seconds
// Retry-After counts from.
func parseRateLimitedAt(err error, now time.Time) (acmeRateLimit, bool) {
	rejections, ok := rateLimitedProblems(err)
	if !ok {
		return acmeRateLimit{}, false
	}
	// lego's per-domain sets unwrap in map order; sort so the result is stable.
	slices.SortFunc(rejections, func(a, b rateLimitRejection) int {
		return strings.Compare(a.details.Detail, b.details.Detail)
	})

	limit := acmeRateLimit{}
	seen := map[string]struct{}{}
	add := func(name string) {
		if !plausibleHostname(name) {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		limit.identifiers = append(limit.identifiers, name)
	}

	for _, rejection := range rejections {
		details := rejection.details
		for _, sub := range details.SubProblems {
			add(sub.Identifier.Value)
		}
		for _, match := range quotedNamePattern.FindAllStringSubmatch(details.Detail, -1) {
			add(match[1])
		}

		retryAt, ok := parseRetryAfterHeader(rejection.retryAfter, now)
		if !ok {
			retryAt = retryAfterFromDetail(details.Detail)
		}
		if retryAt.After(limit.retryAfter) {
			limit.retryAfter = retryAt
		}
	}

	return limit, true
}

// parseRetryAfterHeader reads a Retry-After value in either form RFC 9110
// §10.2.3 allows: delta-seconds (a non-negative integer) or an HTTP-date.
// A delay longer than maxRateLimitHold, however many digits, is read as the
// longest hold: it still names a real rate limit.
func parseRetryAfterHeader(value string, now time.Time) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	seconds, err := strconv.ParseUint(value, 10, 64)
	if err == nil || errors.Is(err, strconv.ErrRange) {
		delay := maxRateLimitHold
		if err == nil && seconds < uint64(maxRateLimitHold/time.Second) {
			delay = time.Duration(seconds) * time.Second
		}
		return now.Add(delay), true
	}
	if at, err := http.ParseTime(value); err == nil {
		return at, true
	}
	return time.Time{}, false
}

// retryAfterFromDetail extracts the retry time Boulder embeds in a problem's
// detail text, or zero when there is none it can read.
func retryAfterFromDetail(detail string) time.Time {
	match := retryAfterPattern.FindStringSubmatch(detail)
	if match == nil {
		return time.Time{}
	}
	for _, layout := range retryAfterLayouts {
		if parsed, err := time.Parse(layout, match[1]); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

// rateLimitedProblems walks an error tree for rateLimited problems. Single
// wraps are followed down; at a multi-error node (lego's per-domain failure
// sets, errors.Join) every branch must be a rate limit, so the answer does
// not depend on which member lego's map iteration happens to put first.
func rateLimitedProblems(err error) ([]rateLimitRejection, bool) {
	if limited, ok := err.(*acme.RateLimitedError); ok {
		rejection := rateLimitRejection{details: limited.ProblemDetails, retryAfter: limited.RetryAfter}
		return []rateLimitRejection{rejection}, limited.Type == acmeRateLimitedProblem
	}

	if details, ok := err.(*acme.ProblemDetails); ok {
		return []rateLimitRejection{{details: details}}, details.Type == acmeRateLimitedProblem
	}

	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		branches := multi.Unwrap()
		if len(branches) == 0 {
			return nil, false
		}
		problems := []rateLimitRejection{}
		for _, branch := range branches {
			found, ok := rateLimitedProblems(branch)
			if !ok {
				return nil, false
			}
			problems = append(problems, found...)
		}
		return problems, true
	}

	if next := errors.Unwrap(err); next != nil {
		return rateLimitedProblems(next)
	}
	return nil, false
}

// plausibleHostname filters quoted strings that cannot be order identifiers —
// URLs, prose — before they are blamed for a rate limit.
func plausibleHostname(name string) bool {
	if name == "" || strings.ContainsAny(name, " /:") {
		return false
	}
	return strings.Contains(name, ".")
}

// rateLimitedDomains maps a rate-limit rejection's identifiers onto the
// members of the attempted order: an exact member, or the wildcard member
// whose authorization the identifier names. Only when nothing matched, every
// member under the identifier as a registered domain is blamed instead —
// limits like "too many certificates already issued" throttle the whole
// registration, not one hostname.
func rateLimitedDomains(limit acmeRateLimit, domains []string) []string {
	failed := []string{}
	for _, domain := range domains {
		for _, identifier := range limit.identifiers {
			if domain == identifier || domain == "*."+identifier {
				failed = append(failed, domain)
				break
			}
		}
	}
	if len(failed) > 0 {
		return failed
	}

	for _, domain := range domains {
		for _, identifier := range limit.identifiers {
			if strings.HasSuffix(domain, "."+identifier) {
				failed = append(failed, domain)
				break
			}
		}
	}
	return failed
}

// failedDomainsFromError names the attempted domains a failed order blames:
// lego's per-domain error lines, in both of its shapes, and the identifiers
// of RFC 8555 subproblems anywhere in the error tree (a new-order rejection
// naming the identifier it refuses).
//
// The finalize stage (certificate.obtainError) prints "<domain>: <cause>";
// the challenge stage (resolver.obtainError), where DNS-01 and HTTP-01
// validation fails, prints "[<domain>] <cause>". That set is a map whose
// Unwrap returns the causes without their domains, so its text is the only
// place the domain survives.
func failedDomainsFromError(err error, domains []string) []string {
	lines := strings.Split(err.Error(), "\n")
	for idx, line := range lines {
		lines[idx] = strings.TrimSpace(line)
	}
	identifiers := subproblemIdentifiers(err)

	failed := []string{}
	for _, domain := range domains {
		if blamedByLine(lines, domain) || slices.ContainsFunc(identifiers, func(identifier string) bool {
			return domain == identifier || domain == "*."+identifier
		}) {
			failed = append(failed, domain)
		}
	}
	return failed
}

// blamedByLine reports whether a per-domain failure line, in either of lego's
// shapes, starts with the domain.
func blamedByLine(lines []string, domain string) bool {
	finalize, challenge := domain+": ", "["+domain+"] "
	for _, line := range lines {
		if strings.HasPrefix(line, finalize) || strings.HasPrefix(line, challenge) {
			return true
		}
	}
	return false
}

// subproblemIdentifiers collects the identifier of every subproblem in an
// error tree, following single wraps and every branch of a multi-error.
func subproblemIdentifiers(err error) []string {
	switch node := err.(type) {
	case nil:
		return nil
	case *acme.ProblemDetails:
		identifiers := []string{}
		for _, sub := range node.SubProblems {
			if sub.Identifier.Value != "" {
				identifiers = append(identifiers, sub.Identifier.Value)
			}
		}
		return identifiers
	case interface{ Unwrap() []error }:
		identifiers := []string{}
		for _, branch := range node.Unwrap() {
			identifiers = append(identifiers, subproblemIdentifiers(branch)...)
		}
		return identifiers
	}
	return subproblemIdentifiers(errors.Unwrap(err))
}
