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
	seen sync.Map // scheme "\x00" host "\x00" path -> bool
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
	memo := s.status.Load()
	if memo == nil || memo.snap != snap {
		fresh := &statusMemo{snap: snap}
		if s.status.CompareAndSwap(memo, fresh) {
			memo = fresh
		} else if memo = s.status.Load(); memo.snap != snap {
			// Another reader started a memo for another snapshot.
			return snap.decide(PartsOfStored(scheme, host, path)).InScope
		}
	}
	key := scheme + "\x00" + host + "\x00" + path
	if status, ok := memo.seen.Load(key); ok {
		return status.(bool)
	}
	status := snap.decide(PartsOfStored(scheme, host, path)).InScope
	if memo.size.Add(1) <= maxStatusMemo {
		memo.seen.Store(key, status)
	}
	return status
}

// NodeInScope is the scope status of the sitemap node named name, judged on
// the node's own URL: its origin, and its path with any placeholder such as
// {int} taken as literal text. A name that is not a URL is in scope.
func (s *Store) NodeInScope(name string) bool {
	u, err := url.Parse(name)
	if err != nil || u.Scheme == "" {
		return true
	}
	return s.StoredInScope(u.Scheme, u.Host, u.Path)
}
