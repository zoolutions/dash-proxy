package server

// The managers are installed once at boot, before Start, and read by deploys,
// removals, the handler and RPC: under serviceLock, like every field reachable
// from several goroutines. Callers read them through the getters, never while
// holding serviceLock (RWMutex is not reentrant).

// SetDynamicDomainManager installs the dynamic domain coordinator and
// reconciles it with the already-restored services.
func (r *Router) SetDynamicDomainManager(manager *DynamicDomainManager) {
	services := map[string]ServiceOptions{}

	r.withWriteLock(func() error {
		r.dynamicDomainManager = manager

		for name, service := range r.services.All() {
			services[name] = service.options
		}
		return nil
	})

	for name, options := range services {
		manager.ServiceDeployed(name, options)
	}
}

func (r *Router) DynamicDomainManager() *DynamicDomainManager {
	r.serviceLock.RLock()
	defer r.serviceLock.RUnlock()

	return r.dynamicDomainManager
}

// SetDynamicRedirectManager installs the dynamic redirect coordinator and
// reconciles it with the already-restored services.
func (r *Router) SetDynamicRedirectManager(manager *DynamicRedirectManager) {
	services := map[string]ServiceOptions{}

	r.withWriteLock(func() error {
		r.dynamicRedirectManager = manager

		for name, service := range r.services.All() {
			services[name] = service.options
		}
		return nil
	})

	for name, options := range services {
		manager.ServiceDeployed(name, options)
	}
}

func (r *Router) DynamicRedirectManager() *DynamicRedirectManager {
	r.serviceLock.RLock()
	defer r.serviceLock.RUnlock()

	return r.dynamicRedirectManager
}

// SetDynamicDenyManager installs the polled deny rules coordinator and
// reconciles it with the already-restored services, which enforces their
// persisted rules before the server takes its first request.
func (r *Router) SetDynamicDenyManager(manager *DynamicDenyManager) {
	services := map[string]ServiceOptions{}

	r.withWriteLock(func() error {
		r.dynamicDenyManager = manager

		for name, service := range r.services.All() {
			services[name] = service.options
		}
		return nil
	})

	for name, options := range services {
		manager.ServiceDeployed(name, options)
	}
}

func (r *Router) DynamicDenyManager() *DynamicDenyManager {
	r.serviceLock.RLock()
	defer r.serviceLock.RUnlock()

	return r.dynamicDenyManager
}
