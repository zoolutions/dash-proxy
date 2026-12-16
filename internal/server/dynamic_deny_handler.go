package server

import (
	"net/http"
	"time"
)

const denyRefreshPath = "/.kamal-proxy/deny/refresh"

// WrapHandler mounts the deny refresh nudge ahead of the proxy's regular
// request handling, beside the domains and redirects ones.
func (dm *DynamicDenyManager) WrapHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == denyRefreshPath {
			dm.handleRefresh(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Private

// handleRefresh accepts an authenticated nudge to re-poll every deny source
// now. It carries no rules: the poll stays the single source of truth.
func (dm *DynamicDenyManager) handleRefresh(w http.ResponseWriter, r *http.Request) {
	refreshNudge{
		Kind:       "deny",
		Token:      dm.config.RefreshToken,
		HasSources: dm.HasSources,
		TryClaim:   dm.tryClaimRefresh,
		Refresh:    dm.RefreshAll,
	}.serve(w, r)
}

func (dm *DynamicDenyManager) tryClaimRefresh() bool {
	dm.mu.Lock()
	defer dm.mu.Unlock()

	if time.Since(dm.lastRefresh) < refreshMinInterval {
		return false
	}
	dm.lastRefresh = time.Now()
	return true
}
