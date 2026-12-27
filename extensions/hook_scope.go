package extensions

import (
	"fmt"
	"net/http"
	"net/url"
	"sync/atomic"

	"github.com/Shopify/go-lua"
	"github.com/tfkr-ae/marasi/stream"
	marasiws "github.com/tfkr-ae/marasi/websocket"
)

// hookInvocationScope bounds the lifetime of all userdata handles passed into
// or derived during a single packaged hook invocation. Calling revoke() in Go
// when the hook returns immediately invalidates every handle sharing it.
type hookInvocationScope struct {
	revoked atomic.Bool
}

func (s *hookInvocationScope) revoke() {
	if s != nil {
		s.revoked.Store(true)
	}
}

func (s *hookInvocationScope) isRevoked() bool {
	return s != nil && s.revoked.Load()
}

type hookScoped interface {
	hookScope() *hookInvocationScope
}

type scopedHandle[T any] struct {
	value T
	scope *hookInvocationScope
}

func (h *scopedHandle[T]) hookScope() *hookInvocationScope {
	if h == nil {
		return nil
	}
	return h.scope
}

func isHookScopedUserData(l *lua.State, idx int) bool {
	if l.Top() < idx || l.TypeOf(idx) != lua.TypeUserData {
		return false
	}
	scoped, ok := l.ToUserData(idx).(hookScoped)
	return ok && scoped.hookScope() != nil
}

func checkNotRevokedUserData(l *lua.State, idx int, owner string) {
	if l.Top() < idx || l.TypeOf(idx) != lua.TypeUserData {
		return
	}
	if scoped, ok := l.ToUserData(idx).(hookScoped); ok && scoped.hookScope().isRevoked() {
		lua.Errorf(l, "%s", fmt.Sprintf("hook handle %s has expired and cannot be used after the hook returns", owner))
	}
}

func pushRequestHandle(l *lua.State, req *Request, scope *hookInvocationScope) {
	if scope != nil {
		l.PushUserData(&scopedHandle[*Request]{value: req, scope: scope})
	} else {
		l.PushUserData(req)
	}
	lua.SetMetaTableNamed(l, "req")
}

func pushResponseHandle(l *lua.State, res *http.Response, scope *hookInvocationScope) {
	if scope != nil {
		l.PushUserData(&scopedHandle[*http.Response]{value: res, scope: scope})
	} else {
		l.PushUserData(res)
	}
	lua.SetMetaTableNamed(l, "res")
}

func pushWebSocketMessageHandle(l *lua.State, msg *marasiws.Message, scope *hookInvocationScope) {
	if scope != nil {
		l.PushUserData(&scopedHandle[*marasiws.Message]{value: msg, scope: scope})
	} else {
		l.PushUserData(msg)
	}
	lua.SetMetaTableNamed(l, "wsmsg")
}

func pushStreamMessageHandle(l *lua.State, msg *stream.LiveMessage, scope *hookInvocationScope) {
	if scope != nil {
		l.PushUserData(&scopedHandle[*stream.LiveMessage]{value: msg, scope: scope})
	} else {
		l.PushUserData(msg)
	}
	lua.SetMetaTableNamed(l, streamMessageType)
}

func pushHeaderHandle(l *lua.State, header *http.Header, scope *hookInvocationScope) {
	if scope != nil {
		l.PushUserData(&scopedHandle[*http.Header]{value: header, scope: scope})
	} else {
		l.PushUserData(header)
	}
	lua.SetMetaTableNamed(l, "header")
}

func pushURLHandle(l *lua.State, u *url.URL, scope *hookInvocationScope) {
	if scope != nil {
		l.PushUserData(&scopedHandle[*url.URL]{value: u, scope: scope})
	} else {
		l.PushUserData(u)
	}
	lua.SetMetaTableNamed(l, "url")
}

func pushHookValue(l *lua.State, metatable string, value any, scope *hookInvocationScope) {
	switch v := value.(type) {
	case *Request:
		pushRequestHandle(l, v, scope)
	case *http.Response:
		pushResponseHandle(l, v, scope)
	case *marasiws.Message:
		pushWebSocketMessageHandle(l, v, scope)
	case *stream.LiveMessage:
		pushStreamMessageHandle(l, v, scope)
	default:
		l.PushUserData(value)
		lua.SetMetaTableNamed(l, metatable)
	}
}

func checkRequestHandle(l *lua.State, idx int) (*Request, *hookInvocationScope) {
	ud := lua.CheckUserData(l, idx, "req")
	switch v := ud.(type) {
	case *Request:
		return v, nil
	case *scopedHandle[*Request]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle req has expired and cannot be used after the hook returns")
		}
		return v.value, v.scope
	default:
		lua.ArgumentError(l, idx, "expected request object")
		return nil, nil
	}
}

func tryRequestHandle(l *lua.State, idx int) (*Request, bool) {
	switch v := l.ToUserData(idx).(type) {
	case *Request:
		return v, true
	case *scopedHandle[*Request]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle req has expired and cannot be used after the hook returns")
		}
		return v.value, true
	default:
		return nil, false
	}
}

func checkResponseHandle(l *lua.State, idx int) (*http.Response, *hookInvocationScope) {
	ud := lua.CheckUserData(l, idx, "res")
	switch v := ud.(type) {
	case *http.Response:
		return v, nil
	case *scopedHandle[*http.Response]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle res has expired and cannot be used after the hook returns")
		}
		return v.value, v.scope
	default:
		lua.ArgumentError(l, idx, "expected response object")
		return nil, nil
	}
}

func tryResponseHandle(l *lua.State, idx int) (*http.Response, bool) {
	switch v := l.ToUserData(idx).(type) {
	case *http.Response:
		return v, true
	case *scopedHandle[*http.Response]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle res has expired and cannot be used after the hook returns")
		}
		return v.value, true
	default:
		return nil, false
	}
}

func checkWebSocketMessageHandle(l *lua.State, idx int) (*marasiws.Message, *hookInvocationScope) {
	ud := lua.CheckUserData(l, idx, "wsmsg")
	switch v := ud.(type) {
	case *marasiws.Message:
		return v, nil
	case *scopedHandle[*marasiws.Message]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle wsmsg has expired and cannot be used after the hook returns")
		}
		return v.value, v.scope
	default:
		lua.ArgumentError(l, idx, "expected wsmsg object")
		return nil, nil
	}
}

func checkStreamMessageHandle(l *lua.State, idx int) (*stream.LiveMessage, *hookInvocationScope) {
	ud := lua.CheckUserData(l, idx, streamMessageType)
	switch v := ud.(type) {
	case *stream.LiveMessage:
		return v, nil
	case *scopedHandle[*stream.LiveMessage]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle streammsg has expired and cannot be used after the hook returns")
		}
		return v.value, v.scope
	default:
		lua.ArgumentError(l, idx, "expected streammsg object")
		return nil, nil
	}
}

func checkHeaderHandle(l *lua.State, idx int) (*http.Header, *hookInvocationScope) {
	ud := lua.CheckUserData(l, idx, "header")
	switch v := ud.(type) {
	case *http.Header:
		return v, nil
	case *scopedHandle[*http.Header]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle header has expired and cannot be used after the hook returns")
		}
		return v.value, v.scope
	default:
		lua.ArgumentError(l, idx, "expected header object")
		return nil, nil
	}
}

func checkURLHandle(l *lua.State, idx int) (*url.URL, *hookInvocationScope) {
	ud := lua.CheckUserData(l, idx, "url")
	switch v := ud.(type) {
	case *url.URL:
		return v, nil
	case *scopedHandle[*url.URL]:
		if v.scope.isRevoked() {
			lua.Errorf(l, "hook handle url has expired and cannot be used after the hook returns")
		}
		return v.value, v.scope
	default:
		lua.ArgumentError(l, idx, "expected url object")
		return nil, nil
	}
}
