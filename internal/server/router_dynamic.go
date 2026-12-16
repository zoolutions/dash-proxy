package server

// SetDynamicDomainManager installs the dynamic domain coordinator and
// reconciles it with the already-restored services.
func (r *Router) SetDynamicDomainManager(manager *DynamicDomainManager) {
	services := map[string]ServiceOptions{}

	r.withReadLock(func() error {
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
	return r.dynamicDomainManager
}

// SetDynamicRedirectManager installs the dynamic redirect coordinator and
// reconciles it with the already-restored services.
func (r *Router) SetDynamicRedirectManager(manager *DynamicRedirectManager) {
	services := map[string]ServiceOptions{}

	r.withReadLock(func() error {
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
	return r.dynamicRedirectManager
}

// SetDynamicDenyManager installs the polled deny rules coordinator and
// reconciles it with the already-restored services, which enforces their
// persisted rules before the server takes its first request.
func (r *Router) SetDynamicDenyManager(manager *DynamicDenyManager) {
	services := map[string]ServiceOptions{}

	r.withReadLock(func() error {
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
	return r.dynamicDenyManager
}
