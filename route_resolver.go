package marasi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/tfkr-ae/marasi/localstore"
)

// routeResolver turns the open project's upstream proxy selection and this
// machine's list in marasi.db into a Route. The proxy asks it before each
// request takes a connection, so an edit retires idle connections before one
// is reused, and again for each new connection.
type routeResolver struct {
	mu            sync.Mutex
	selection     string
	timeout       time.Duration
	storeProvider func(context.Context) (*localstore.Store, error)
}

// UpstreamProxyStatus is the open project's upstream proxy selection.
type UpstreamProxyStatus struct {
	// Name is the selected upstream proxy, or "" for none.
	Name string
	// Configured reports whether Name is in this machine's list. It is true
	// when nothing is selected.
	Configured bool
}

// setStoreProvider attaches a shared local store getter (for example, the
// service instance's localStoreHandle) so route resolution queries marasi.db
// through its reader pool without reopening the database per request.
func (resolver *routeResolver) setStoreProvider(provider func(context.Context) (*localstore.Store, error)) {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	resolver.storeProvider = provider
}

// choose sets the selection and returns the route it resolves to now.
func (resolver *routeResolver) choose(configDir, name string) *Route {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	resolver.selection = name
	return resolver.resolveLocked(configDir)
}

// resolve returns the route for the current selection.
func (resolver *routeResolver) resolve(configDir string) *Route {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	return resolver.resolveLocked(configDir)
}

// setTimeout sets how long reaching an upstream proxy and opening a tunnel
// through it may take.
func (resolver *routeResolver) setTimeout(timeout time.Duration) {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	resolver.timeout = timeout
}

// resolveEntry returns the route for the entry called name, as if it were
// selected, without touching the selection.
func (resolver *routeResolver) resolveEntry(configDir, name string) *Route {
	resolver.mu.Lock()
	timeout := resolver.timeout
	provider := resolver.storeProvider
	resolver.mu.Unlock()
	return (&routeResolver{selection: name, timeout: timeout, storeProvider: provider}).resolve(configDir)
}

// status reports the selection and whether this machine's list has it.
func (resolver *routeResolver) status(configDir string) UpstreamProxyStatus {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	if resolver.selection == "" {
		return UpstreamProxyStatus{Configured: true}
	}
	_, err := resolver.lookupLocked(configDir, resolver.selection)
	return UpstreamProxyStatus{Name: resolver.selection, Configured: err == nil}
}

func (resolver *routeResolver) resolveLocked(configDir string) *Route {
	name := resolver.selection
	if name == "" {
		// Direct needs no list, so an unreadable store cannot stop it.
		return DirectRoute()
	}
	entry, err := resolver.lookupLocked(configDir, name)
	route := &Route{Name: name, timeout: resolver.timeout}
	if errors.Is(err, localstore.ErrNotFound) {
		route.failure = route.fail(UpstreamProxyNotConfigured, "not configured on this machine", nil)
		return route
	}
	if err != nil {
		route.failure = route.fail(UpstreamProxyInvalid, "machine configuration cannot be read", err)
		return route
	}
	parsed, address, err := ParseUpstreamProxyURL(entry.URL)
	if err != nil {
		// The error names the field at fault and never quotes the URL.
		route.failure = route.fail(UpstreamProxyInvalid, err.Error(), err)
		return route
	}
	route.Scheme, route.Host, route.Port = address.Scheme, address.Host, address.Port
	route.credentials = parsed.User
	route.ca = entry.CA
	if entry.CA != "" {
		if _, err := ParseUpstreamProxyCA(entry.CA); err != nil {
			route.failure = route.fail(UpstreamProxyInvalid, err.Error(), err)
		}
	}
	return route
}

func (resolver *routeResolver) lookupLocked(configDir, name string) (localstore.UpstreamProxyRecord, error) {
	if resolver.storeProvider != nil {
		store, err := resolver.storeProvider(context.Background())
		if err != nil {
			return localstore.UpstreamProxyRecord{}, err
		}
		return store.GetUpstreamProxy(context.Background(), name)
	}
	if configDir == "" {
		return localstore.UpstreamProxyRecord{}, localstore.ErrNotFound
	}
	if !machineConfigExists(configDir) {
		return localstore.UpstreamProxyRecord{}, localstore.ErrNotFound
	}
	var entry localstore.UpstreamProxyRecord
	err := withConfigStore(context.Background(), configDir, func(store *localstore.Store) error {
		var getErr error
		entry, getErr = store.GetUpstreamProxy(context.Background(), name)
		return getErr
	})
	return entry, err
}

func machineConfigExists(configDir string) bool {
	if _, err := os.Stat(filepath.Join(configDir, "marasi.db")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(configDir, "marasi_config.yaml")); err == nil {
		return true
	}
	return false
}

// SetLocalStoreProvider attaches a shared local store getter so route
// resolution reads upstream proxies through the instance's open marasi.db pool.
func (proxy *Proxy) SetLocalStoreProvider(provider func(context.Context) (*localstore.Store, error)) {
	if proxy == nil {
		return
	}
	proxy.routes.setStoreProvider(provider)
}

// SelectUpstreamProxy makes name the upstream proxy new connections to the
// origin go through, or a direct connection when name is "". It dials
// nothing. A name missing from this machine's list fails every request
// closed until it is added or the selection changes.
func (proxy *Proxy) SelectUpstreamProxy(name string) {
	proxy.applyRoute(proxy.routes.choose(proxy.ConfigDir, name))
}

// UpstreamProxyStatus returns the selection and whether it is configured.
func (proxy *Proxy) UpstreamProxyStatus() UpstreamProxyStatus {
	return proxy.routes.status(proxy.ConfigDir)
}

// resolveRoute returns the route for a request or a new connection, swapping the current
// route first when the selection or the list changed what it resolves to.
func (proxy *Proxy) resolveRoute() *Route {
	return proxy.applyRoute(proxy.routes.resolve(proxy.ConfigDir))
}

// applyRoute installs resolved unless the current route already reaches the
// origin the same way, and returns the route now current.
func (proxy *Proxy) applyRoute(resolved *Route) *Route {
	proxy.routeMu.Lock()
	defer proxy.routeMu.Unlock()
	if current := proxy.CurrentRoute(); sameRoute(current, resolved) {
		return current
	}
	proxy.setRoute(resolved)
	return resolved
}
