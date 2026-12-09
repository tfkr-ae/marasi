package scope

import (
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
)

// maxStatusMemo is the most distinct scheme, host and path triples one
// scope remembers a status for. Past it, a status is decided each time,
// which costs about as much as the lookup.
const maxStatusMemo = 1 << 16

// statusMemo is the scope status of each distinct scheme, host and path
// asked about under one snapshot (GLOSSARY Scope status). A scope change
// swaps the snapshot, which starts a new memo.
type statusMemo struct {
	snap *snapshot
	// seen maps scheme "\x00" host "\x00" path, or "\x01" node name, to a
	// bool, and "\x02" host to a hostStatus.
	seen sync.Map
	size atomic.Int64
}

// PartsOfStored gives the parts of a stored pair from its scheme, its host,
// which may carry a port, and its path, which may carry a query.
func PartsOfStored(scheme, host, path string) Parts {
	path, _, _ = strings.Cut(path, "?")
	return PartsOfURL(&url.URL{Scheme: scheme, Host: host, Path: path})
}

// StoredInScope is the scope status of a stored pair with scheme, host and
// path, under the scope as it is now: in scope while the switch is off,
// otherwise as the rules and the default policy decide. It is worked out
// once per distinct scheme, host and path until the scope next changes.
func (s *Store) StoredInScope(scheme, host, path string) bool {
	path, _, _ = strings.Cut(path, "?")
	snap := s.current.Load()
	if !snap.settings.Enabled {
		return true
	}
	memo := s.memo(snap)
	key := scheme + "\x00" + host + "\x00" + path
	if memo != nil {
		if status, ok := memo.seen.Load(key); ok {
			return status.(bool)
		}
	}
	status := snap.decide(PartsOfStored(scheme, host, path)).InScope
	memo.remember(key, status)
	return status
}

// NodeInScope is the scope status of the sitemap node named name, judged on
// the node's own URL: its origin, and its path with any placeholder such as
// {int} taken as literal text. A name that is not a URL is in scope.
func (s *Store) NodeInScope(name string) bool {
	snap := s.current.Load()
	if !snap.settings.Enabled {
		return true
	}
	memo := s.memo(snap)
	key := "\x01" + name // no stored scheme starts with \x01
	if memo != nil {
		if status, ok := memo.seen.Load(key); ok {
			return status.(bool)
		}
	}
	status := true
	if u, err := url.Parse(name); err == nil && u.Scheme != "" {
		status = snap.decide(PartsOfURL(u)).InScope
	}
	memo.remember(key, status)
	return status
}

// hostStatus is HostInScope's answer for one stored host.
type hostStatus struct{ inScope, decided bool }

// HostInScope is the scope status every stored pair with host (which may
// carry a port) shares, when the host alone decides it: decided is false
// when an enabled rule that could apply to the host has a scheme, port or
// path pattern, so its pairs must be judged one by one. While the switch is
// off every host is decided in scope. It is worked out once per host until
// the scope next changes.
func (s *Store) HostInScope(host string) (inScope, decided bool) {
	snap := s.current.Load()
	if !snap.settings.Enabled {
		return true, true
	}
	memo := s.memo(snap)
	key := "\x02" + host // no stored scheme starts with \x02
	if memo != nil {
		if status, ok := memo.seen.Load(key); ok {
			return status.(hostStatus).inScope, status.(hostStatus).decided
		}
	}
	status := snap.hostStatus(PartsOfStored("http", host, "/"))
	memo.remember(key, status)
	return status.inScope, status.decided
}

// HostsCanDecide is false when HostInScope decides no host: the switch is
// on and an enabled rule for any host has a scheme, port or path pattern.
func (s *Store) HostsCanDecide() bool {
	snap := s.current.Load()
	if !snap.settings.Enabled {
		return true
	}
	for _, rules := range [][]compiledRule{snap.excludes, snap.includes} {
		for i := range rules {
			if r := &rules[i]; r.host.any && !(r.scheme.any && r.port.any && r.path.any) {
				return false
			}
		}
	}
	return true
}

// hostStatus decides parts by host alone, when no enabled rule whose host
// pattern matches parts.Host has another pattern.
func (snap *snapshot) hostStatus(parts Parts) hostStatus {
	for _, rules := range [][]compiledRule{snap.excludes, snap.includes} {
		for i := range rules {
			r := &rules[i]
			if r.host.match(parts.Host) && !(r.scheme.any && r.port.any && r.path.any) {
				return hostStatus{}
			}
		}
	}
	return hostStatus{inScope: snap.match(parts).InScope, decided: true}
}

// memo is the status memo of snap, or nil when another reader has just
// started one for a newer snapshot.
func (s *Store) memo(snap *snapshot) *statusMemo {
	memo := s.status.Load()
	if memo != nil && memo.snap == snap {
		return memo
	}
	fresh := &statusMemo{snap: snap}
	if s.status.CompareAndSwap(memo, fresh) {
		return fresh
	}
	if memo = s.status.Load(); memo.snap == snap {
		return memo
	}
	return nil
}

// remember keeps status for key while the memo has room. A nil memo keeps
// nothing.
func (m *statusMemo) remember(key string, status any) {
	if m != nil && m.size.Add(1) <= maxStatusMemo {
		m.seen.Store(key, status)
	}
}
