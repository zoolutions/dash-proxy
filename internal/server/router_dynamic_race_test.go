package server

import (
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Installing a manager while deploys, removals and the getters read it: run.go
// installs them before Start, so production never overlaps the two, but the
// fields are shared and only -race proves they are guarded.
func TestRouter_ManagerInstallRacesDeployRemoveAndGetters(t *testing.T) {
	tests := []struct {
		name    string
		install func(t *testing.T, router *Router) (set func(i int), get func() bool)
	}{
		{"deny", func(t *testing.T, router *Router) (func(int), func() bool) {
			managers := [2]*DynamicDenyManager{}
			for i := range managers {
				managers[i] = NewDynamicDenyManager(DynamicDenyConfig{StatePath: filepath.Join(t.TempDir(), "deny.state")}, router)
				t.Cleanup(managers[i].Stop)
			}
			return func(i int) { router.SetDynamicDenyManager(managers[i%2]) },
				func() bool { return router.DynamicDenyManager() != nil }
		}},
		{"redirect", func(t *testing.T, router *Router) (func(int), func() bool) {
			managers := [2]*DynamicRedirectManager{}
			for i := range managers {
				managers[i] = NewDynamicRedirectManager(DynamicRedirectConfig{StatePath: filepath.Join(t.TempDir(), "redirects.state")}, router)
				t.Cleanup(managers[i].Stop)
			}
			return func(i int) { router.SetDynamicRedirectManager(managers[i%2]) },
				func() bool { return router.DynamicRedirectManager() != nil }
		}},
		{"domains", func(t *testing.T, router *Router) (func(int), func() bool) {
			managers := [2]*DynamicDomainManager{}
			for i := range managers {
				managers[i] = NewDynamicDomainManager(DynamicDomainConfig{StatePath: filepath.Join(t.TempDir(), "domains.state")}, testSANCertManager(t), router)
				t.Cleanup(managers[i].Stop)
			}
			return func(i int) { router.SetDynamicDomainManager(managers[i%2]) },
				func() bool { return router.DynamicDomainManager() != nil }
		}},
		{"san certificates", func(t *testing.T, router *Router) (func(int), func() bool) {
			managers := [2]*SANCertManager{{}, {}}
			return func(i int) { router.SetSANCertManager(managers[i%2]) },
				func() bool { return router.SANCertManager() != nil }
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := testRouter(t)
			_, target := testBackend(t, "ok", http.StatusOK)

			// No source, so no poller starts: the race is the router's alone.
			deploy := func() error {
				return router.DeployService("service1", []string{target}, defaultEmptyReaders, defaultServiceOptions, defaultTargetOptions, defaultDeploymentOptions)
			}
			require.NoError(t, deploy())

			set, get := tt.install(t, router)
			set(0)

			var wg sync.WaitGroup
			errs := make(chan error, 100)

			wg.Go(func() {
				for i := range 50 {
					set(i)
				}
			})
			wg.Go(func() {
				for range 25 {
					if err := router.RemoveService("service1"); err != nil && !errors.Is(err, ErrorServiceNotFound) {
						errs <- err
					}
					if err := deploy(); err != nil {
						errs <- err
					}
				}
			})
			wg.Go(func() {
				for range 50 {
					if !get() {
						errs <- errors.New("getter returned nil after install")
					}
				}
			})

			wg.Wait()
			close(errs)

			for err := range errs {
				assert.NoError(t, err)
			}
			assert.True(t, get())
		})
	}
}
