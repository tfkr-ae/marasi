package extensions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/Shopify/goluago/util"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/contentcoding"
	"github.com/tfkr-ae/marasi/scope"
)

var globalCallbackCounter uint64

// RegisterType creates a new metatable in the Lua state and associates it with a name.
// It registers methods for the type and a `__tostring` metamethod, and records
// them in the reference under summary. This is a generic helper for exposing Go types to Lua.
func RegisterType(extension *Runtime, name, summary string, methods []APIFunction, toString func(l *lua.State) int) {
	l := extension.regLuaState()
	functions := make(map[string]lua.Function, len(methods))
	for _, method := range methods {
		if err := ValidateAPIFunction(method); err != nil {
			panic(fmt.Sprintf("registering %s:%s: %v", name, method.Name, err))
		}
		functions[method.Name] = wrapAPIFunction(extension.regVM, name, method)
	}
	lua.NewMetaTable(l, name)
	l.PushGoFunction(FunctionIndex(functions))
	l.SetField(-2, "__index")
	l.PushGoFunction(toString)
	l.SetField(-2, "__tostring")
	l.Pop(1)
	extension.recordType(name, summary, methods)
}

// FunctionIndex returns a Lua function that acts as an `__index` metamethod.
// It looks up a field name in the provided functions map and pushes the corresponding
// function onto the stack if found.
func FunctionIndex(functions map[string]lua.Function) func(l *lua.State) int {
	return func(l *lua.State) int {
		field := lua.CheckString(l, 2)
		if function, ok := functions[field]; ok {
			l.PushGoFunction(function)
		} else {
			l.PushNil()
		}
		return 1
	}
}

// RequestBuilder provides a fluent interface for constructing and sending HTTP requests
// from within a Lua environment. It allows for method, URL, body, headers, and cookies
// to be set before sending the request. Redirects are not followed by default.
type RequestBuilder struct {
	client          *http.Client
	method          string
	url             *url.URL
	body            string
	headers         http.Header
	cookies         []*http.Cookie
	metadata        map[string]any
	followRedirects bool
}

// maxRequestBuilderDecodedBytes bounds automatic response decompression for
// RequestBuilder responses, matching the proxy's default 64 MiB body threshold.
const maxRequestBuilderDecodedBytes = 64 << 20

// NewRequestBuilder creates and returns a new RequestBuilder instance.
// It is initialized with an HTTP client that will be used to send the request.
func NewRequestBuilder(client *http.Client) *RequestBuilder {
	return &RequestBuilder{
		client:   client,
		headers:  make(http.Header),
		cookies:  make([]*http.Cookie, 0),
		metadata: make(map[string]any),
		url:      &url.URL{},
	}
}

// httpClient returns a shallow clone of builder.client sharing its Transport,
// disabling automatic redirect following unless followRedirects is enabled.
func (builder *RequestBuilder) httpClient() *http.Client {
	var client http.Client
	if builder.client != nil {
		client = *builder.client
	}
	if !builder.followRedirects {
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	return &client
}

// setHeader sets a header on the builder, keeping builder.cookies synchronized
// when editing the Cookie header.
func (builder *RequestBuilder) setHeader(name, value string) {
	builder.headers.Set(name, value)
	if http.CanonicalHeaderKey(name) == "Cookie" {
		builder.cookies = make([]*http.Cookie, 0)
		builder.takeCookies()
	}
}

// addHeader appends a header value on the builder, moving any added Cookie
// values into builder.cookies so cookie state stays synchronized.
func (builder *RequestBuilder) addHeader(name, value string) {
	builder.headers.Add(name, value)
	if http.CanonicalHeaderKey(name) == "Cookie" {
		builder.takeCookies()
	}
}

// deleteHeader removes a header from the builder, clearing builder.cookies
// when deleting the Cookie header.
func (builder *RequestBuilder) deleteHeader(name string) {
	builder.headers.Del(name)
	if http.CanonicalHeaderKey(name) == "Cookie" {
		builder.cookies = make([]*http.Cookie, 0)
	}
}

// decodeRequestBuilderResponse decodes a known Content-Encoding response body
// when the outgoing request did not explicitly set Accept-Encoding, so
// RequestBuilder callers receive readable text bodies even against origins that
// always compress responses.
func decodeRequestBuilderResponse(req *http.Request, resp *http.Response, body []byte) []byte {
	if req != nil && req.Header.Get("Accept-Encoding") != "" {
		return body
	}
	if resp == nil || len(body) == 0 {
		return body
	}
	codings := contentcoding.Parse(resp.Header.Values("Content-Encoding"))
	if len(codings) == 0 || !contentcoding.Known(codings) {
		return body
	}
	decoded, err := contentcoding.Decode(codings, body, maxRequestBuilderDecodedBytes)
	if err != nil {
		return body
	}
	resp.Header.Del("Content-Encoding")
	resp.ContentLength = int64(len(decoded))
	if resp.Header.Get("Content-Length") != "" {
		resp.Header.Set("Content-Length", strconv.Itoa(len(decoded)))
	}
	return decoded
}

// prepare sets on req what the builder holds, with the metadata, extension ID,
// and causal sender chain in the headers that the proxy reads them from. The
// builder is left as it was, so it can send again.
func (builder *RequestBuilder) prepare(req *http.Request, extensionID string, chain []uuid.UUID) error {
	metadata := make(map[string]any, len(builder.metadata)+2)
	maps.Copy(metadata, builder.metadata)
	metadata["request_builder"] = true
	metadata["marasi_rig_id"] = extensionID
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("encoding metadata: %w", err)
	}
	req.Header = builder.headers.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("x-marasi-metadata", string(encoded))
	for _, c := range builder.cookies {
		req.AddCookie(c)
	}
	req.Header.Set("x-extension-id", extensionID)
	if formatted := core.FormatExtensionChain(chain); formatted != "" {
		req.Header.Set(core.ExtensionChainHeader, formatted)
	} else {
		req.Header.Del(core.ExtensionChainHeader)
	}
	return nil
}

func pushCookies(l *lua.State, cookies []*http.Cookie) int {
	l.CreateTable(len(cookies), 0)
	for i, c := range cookies {
		l.PushInteger(i + 1)
		l.PushUserData(c)
		lua.SetMetaTableNamed(l, "cookie")
		l.SetTable(-3)
	}
	return 1
}

func replaceCookie(cookies []*http.Cookie, cookie *http.Cookie) []*http.Cookie {
	for i, existing := range cookies {
		if existing.Name == cookie.Name {
			cookies[i] = cookie
			return cookies
		}
	}
	return append(cookies, cookie)
}

// checkHighlightArg validates a Lua highlight argument at idx: nil/none to
// clear, or an exact whole number in [domain.MinHighlight, domain.MaxHighlight].
func checkHighlightArg(l *lua.State, idx int) *int {
	if l.IsNoneOrNil(idx) {
		return nil
	}
	if l.TypeOf(idx) != lua.TypeNumber {
		lua.ArgumentError(l, idx, fmt.Sprintf("highlight must be an integer from %d to %d or nil", domain.MinHighlight, domain.MaxHighlight))
		return nil
	}
	n, ok := l.ToNumber(idx)
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < float64(domain.MinHighlight) || n > float64(domain.MaxHighlight) {
		lua.ArgumentError(l, idx, fmt.Sprintf("highlight must be an integer from %d to %d or nil", domain.MinHighlight, domain.MaxHighlight))
		return nil
	}
	v := int(n)
	return &v
}

// cookiesArgument returns the cookies in the table at argument 2.
func cookiesArgument(l *lua.State) []*http.Cookie {
	if l.TypeOf(2) != lua.TypeTable {
		lua.ArgumentError(l, 2, "expected table")
	}
	var cookies []*http.Cookie
	l.PushNil()
	for l.Next(2) {
		if c, ok := l.ToUserData(-1).(*http.Cookie); ok {
			cookies = append(cookies, c)
		}
		l.Pop(1)
	}
	return cookies
}

// mergeExtensionMetadata merges the table at argument 2 into the metadata that
// the extension called name has in metadata, and returns metadata.
func mergeExtensionMetadata(l *lua.State, name string, metadata map[string]any) map[string]any {
	added := checkMetadata(l, 2)
	if metadata == nil {
		metadata = make(map[string]any)
	}
	own, _ := metadata[name].(map[string]any)
	if own == nil {
		own = make(map[string]any)
	}
	maps.Copy(own, added)
	metadata[name] = own
	return metadata
}

// takeCookies moves the cookies of the builder's Cookie header into its
// cookies, which are added to the header when a request is sent. What does
// not parse as a cookie stays in the header, so it is still sent.
func (builder *RequestBuilder) takeCookies() {
	var rest []string
	for _, line := range builder.headers["Cookie"] {
		for _, part := range strings.Split(line, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			parsed := (&http.Request{Header: http.Header{"Cookie": {part}}}).Cookies()
			if len(parsed) == 0 {
				rest = append(rest, part)
			}
			builder.cookies = append(builder.cookies, parsed...)
		}
	}
	builder.headers.Del("Cookie")
	if len(rest) > 0 {
		builder.headers.Set("Cookie", strings.Join(rest, "; "))
	}
}

// logCallbackError writes the error a send_async callback raised to both the
// extension's log stream (extension.log) and the Proxy log. Nothing waits for
// the callback, so nothing else would report it.
func (extension *Runtime) logCallbackError(source ExtensionLogSource, err error) {
	if source == "" {
		source = ExtensionLogSourceHook
	}
	msg := fmt.Sprintf("Running send_async callback : %s", err.Error())
	extension.RecordLog(ExtensionLog{
		Time:   time.Now().UTC(),
		Level:  ExtensionLogLevelError,
		Source: source,
		Text:   msg,
	})
	if extension.service == nil {
		return
	}
	if extension.isWorkshopRuntime() {
		_ = extension.service.WriteLog("ERROR", msg)
		return
	}
	_ = extension.service.WriteLog("ERROR", msg, core.LogWithExtensionID(extension.Data.ID))
}

func (extension *Runtime) asyncCounter(vm *vmInstance) *atomic.Int32 {
	if vm != nil && vm.gen != nil {
		return &vm.gen.asyncInFlight
	}
	return &extension.asyncInFlight
}

func (extension *Runtime) tryAcquireAsyncSlot(vm *vmInstance) bool {
	counter := extension.asyncCounter(vm)
	for {
		cur := counter.Load()
		if cur >= MaxConcurrentAsyncRequests {
			return false
		}
		if counter.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (extension *Runtime) releaseAsyncSlot(vm *vmInstance) {
	extension.asyncCounter(vm).Add(-1)
}

// RegisterScopeType registers the scope type, from marasi:scope(). It reads
// the open project's stored scope and changes it through the same store as
// the control API, so a change persists, applies to the next request and
// publishes scope.updated. A rule an extension adds is owned by it
// (docs/adr/2026-12-08-scope-is-stored-data-not-a-lua-extension.md).
func RegisterScopeType(extension *Runtime) {
	pushDecision := func(l *lua.State, decision scope.Decision) int {
		l.PushBoolean(decision.InScope)
		if decision.Rule == nil {
			l.PushNil()
		} else {
			l.PushInteger(int(decision.Rule.ID))
		}
		return 2
	}
	actor := func() scope.Actor {
		if extension.isWorkshopRuntime() {
			return scope.ProjectActor
		}
		return scope.ExtensionActor(extension.Data.ID.String())
	}
	// writable refuses a write from Lua that outlives its extension: once
	// the extension is removed or its project closes, its execution
	// context is cancelled before its rules are deleted.
	writable := func(l *lua.State) {
		if parentCtx := extension.parentExecutionContext(); parentCtx != nil && parentCtx.Err() != nil {
			lua.Errorf(l, "scope: extension %s is no longer loaded", extension.MetadataSnapshot().Name)
		}
	}
	funcs := []APIFunction{
		{Name: "rules", Signature: "() -> table", Summary: "The rules by id, each a table with id, action (\"include\" or \"exclude\"), scheme, host, port and path (Go regular expressions that must match the whole part; \"\" matches anything), enabled, note, owner (\"project\", \"global\" or \"rig\"), owner_id and orphaned.", VM: VMBoth, Permission: domain.PermissionScopeRead, Effect: EffectRead, Function: func(l *lua.State) int {
			store := lua.CheckUserData(l, 1, "scope").(*scope.Store)
			state := store.State()
			l.CreateTable(len(state.Rules), 0)
			for i, rule := range state.Rules {
				pushScopeRule(l, rule, state.Orphaned(rule))
				l.RawSetInt(-2, i+1)
			}
			return 1
		}},
		{Name: "default_policy", Signature: "() -> string", Summary: "The default policy: \"in\" or \"out\", where a request no enabled rule matches falls.", VM: VMBoth, Permission: domain.PermissionScopeRead, Effect: EffectRead, Function: func(l *lua.State) int {
			store := lua.CheckUserData(l, 1, "scope").(*scope.Store)
			l.PushString(string(store.State().Settings.Default))
			return 1
		}},
		{Name: "enabled", Signature: "() -> boolean", Summary: "The scope switch. While it is off, every request is in scope.", VM: VMBoth, Permission: domain.PermissionScopeRead, Effect: EffectRead, Function: func(l *lua.State) int {
			store := lua.CheckUserData(l, 1, "scope").(*scope.Store)
			l.PushBoolean(store.State().Settings.Enabled)
			return 1
		}},
		{Name: "matches", Signature: "(input: req|res) -> boolean, integer?", Summary: "Whether a request, or a response's request, is in scope as the proxy decides it, and the id of the deciding rule (nil when the default policy or the scope switch decided).", VM: VMBoth, Permission: domain.PermissionScopeRead, Effect: EffectRead, Function: func(l *lua.State) int {
			store := lua.CheckUserData(l, 1, "scope").(*scope.Store)
			var request *http.Request
			if hookReq, ok := tryRequestHandle(l, 2); ok {
				request = hookReq.Request
			} else if res, ok := tryResponseHandle(l, 2); ok {
				request = res.Request
			} else {
				lua.ArgumentError(l, 2, "expected request / response object")
			}
			return pushDecision(l, store.Decide(scope.PartsOfRequest(request)))
		}},
		{Name: "check", Signature: "(url: string) -> boolean, integer?", Summary: "Whether url is in scope as the proxy would decide it, and the id of the deciding rule. A url with no scheme is taken as https.", VM: VMBoth, Permission: domain.PermissionScopeRead, Effect: EffectRead, Function: func(l *lua.State) int {
			store := lua.CheckUserData(l, 1, "scope").(*scope.Store)
			parsed, ok := scope.ParseCheckURL(lua.CheckString(l, 2))
			if !ok {
				lua.ArgumentError(l, 2, "expected a URL")
				return 0
			}
			return pushDecision(l, store.Decide(scope.PartsOfURL(parsed)))
		}},
		{Name: "add_rule", Signature: "(rule: {action: string, scheme?: string, host?: string, port?: string, path?: string, note?: string}) -> integer", Summary: "Stores an enabled rule owned by this rig and returns its id. When a rule with the same action and the same four patterns exists, whoever owns it, returns that rule's id and changes nothing: it is not enabled again, and its owner stays. Raises an error when a pattern does not compile.", VM: VMRoutes, Permission: domain.PermissionScopeWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			store := lua.CheckUserData(l, 1, "scope").(*scope.Store)
			change := checkScopeRuleTable(l, 2)
			writable(l)
			if change.Action == nil {
				lua.ArgumentError(l, 2, "action is required")
			}
			rule := change.Apply(domain.ScopeRule{Enabled: true})
			rule.Owner, rule.OwnerID = domain.ScopeOwnedByExtension, actor().ID
			stored, _, err := store.AddRule(rule)
			if err != nil {
				lua.Errorf(l, "scope: adding a rule: %s", err.Error())
			}
			l.PushInteger(int(stored.ID))
			return 1
		}},
		{Name: "update_rule", Signature: "(id: integer, fields: {action?: string, scheme?: string, host?: string, port?: string, path?: string, note?: string})", Summary: "Changes the given fields of a rule this rig owns. Whether a rule is enabled is the project's choice, so enabled is not a field. Raises an error for an enabled field, a rule it does not own, an unknown id, or a pattern that does not compile.", VM: VMRoutes, Permission: domain.PermissionScopeWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			store := lua.CheckUserData(l, 1, "scope").(*scope.Store)
			id := lua.CheckInteger(l, 2)
			change := checkScopeRuleTable(l, 3)
			writable(l)
			if _, err := store.UpdateRule(actor(), int64(id), change); err != nil {
				lua.Errorf(l, "scope: updating rule %d: %s", id, err.Error())
			}
			return 0
		}},
		{Name: "remove_rule", Signature: "(id: integer)", Summary: "Deletes a rule this rig owns. Raises an error for a rule it does not own or an unknown id.", VM: VMRoutes, Permission: domain.PermissionScopeWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			store := lua.CheckUserData(l, 1, "scope").(*scope.Store)
			id := lua.CheckInteger(l, 2)
			writable(l)
			if _, err := store.DeleteRule(actor(), int64(id)); err != nil {
				lua.Errorf(l, "scope: removing rule %d: %s", id, err.Error())
			}
			return 0
		}},
	}

	RegisterType(extension, "scope", "The open project's scope, from marasi:scope(). Its rules are stored in the project and listed in Compass; the rules a rig adds are owned by it and deleted with it.", funcs, func(l *lua.State) int {
		store := lua.CheckUserData(l, 1, "scope").(*scope.Store)
		state := store.State()
		switchState := "on"
		if !state.Settings.Enabled {
			switchState = "off"
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Scope (%s, default: %s)", switchState, state.Settings.Default)
		if len(state.Rules) == 0 {
			b.WriteString("\n  [No rules]")
		}
		for _, rule := range state.Rules {
			enabled := ""
			if !rule.Enabled {
				enabled = " (disabled)"
			}
			fmt.Fprintf(&b, "\n  - %d %s scheme=%q host=%q port=%q path=%q%s", rule.ID, rule.Action, rule.Scheme, rule.Host, rule.Port, rule.Path, enabled)
		}
		l.PushString(b.String())
		return 1
	})
}

// pushScopeRule pushes rule as a table.
func pushScopeRule(l *lua.State, rule domain.ScopeRule, orphaned bool) {
	l.CreateTable(0, 11)
	l.PushInteger(int(rule.ID))
	l.SetField(-2, "id")
	for _, field := range [][2]string{
		{"action", string(rule.Action)}, {"scheme", rule.Scheme}, {"host", rule.Host}, {"port", rule.Port}, {"path", rule.Path},
		{"note", rule.Note}, {"owner", string(rule.Owner)}, {"owner_id", rule.OwnerID},
	} {
		l.PushString(field[1])
		l.SetField(-2, field[0])
	}
	l.PushBoolean(rule.Enabled)
	l.SetField(-2, "enabled")
	l.PushBoolean(orphaned)
	l.SetField(-2, "orphaned")
}

// checkScopeRuleTable reads the rule fields of the table at index, raising an
// argument error for a field it does not know or a value of the wrong type.
// enabled is refused: the project alone decides whether a rule is enabled,
// so a script run again never enables a rule the tester disabled.
func checkScopeRuleTable(l *lua.State, index int) scope.RuleChange {
	lua.CheckType(l, index, lua.TypeTable)
	var change scope.RuleChange
	text := func(key string) *string {
		if l.TypeOf(-1) != lua.TypeString {
			lua.ArgumentError(l, index, key+" must be a string")
		}
		value, _ := l.ToString(-1)
		return &value
	}
	l.PushNil()
	for l.Next(index) {
		// ToString would turn a number key into a string in place and
		// break Next, so the type is checked first.
		if l.TypeOf(-2) != lua.TypeString {
			lua.ArgumentError(l, index, "rule fields are named")
		}
		key, _ := l.ToString(-2)
		switch key {
		case "action":
			action := domain.ScopeAction(*text(key))
			change.Action = &action
		case "scheme":
			change.Scheme = text(key)
		case "host":
			change.Host = text(key)
		case "port":
			change.Port = text(key)
		case "path":
			change.Path = text(key)
		case "note":
			change.Note = text(key)
		case "enabled":
			lua.ArgumentError(l, index, "enabled is not a rule field here: the project alone decides whether a rule is enabled")
		default:
			lua.ArgumentError(l, index, "unknown rule field "+key)
		}
		l.Pop(1)
	}
	return change
}

// RegisterRegexType registers the `regexp.Regexp` type and its methods with the Lua state.
// This allows Lua scripts to perform regular expression matching, searching, and replacement.
func RegisterRegexType(extension *Runtime) {
	var funcs []APIFunction

	funcs = append(funcs, APIFunction{Name: "match", Signature: "(input: string) -> boolean", Summary: "Checks if the regex matches a string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
		re := lua.CheckUserData(l, 1, "regexp").(*regexp.Regexp)
		input := lua.CheckString(l, 2)
		matched := re.MatchString(input)

		l.PushBoolean(matched)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "is_anchored_match", Signature: "(input: string) -> boolean", Summary: "Checks if the regex matches the entire string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
		re := lua.CheckUserData(l, 1, "regexp").(*regexp.Regexp)
		input := lua.CheckString(l, 2)

		loc := re.FindStringIndex(input)
		isAnchored := loc != nil && loc[0] == 0 && loc[1] == len(input)

		l.PushBoolean(isAnchored)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "find_submatch_indices", Signature: "(input: string) -> table|nil", Summary: "Returns the indices of the first match and its submatches.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
		re := lua.CheckUserData(l, 1, "regexp").(*regexp.Regexp)
		input := lua.CheckString(l, 2)
		indices := re.FindStringSubmatchIndex(input)

		if indices == nil {
			l.PushNil()
			return 1
		}

		util.DeepPush(l, indices)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "find_named_submatch", Signature: "(input: string) -> table|nil", Summary: "Returns a table of named submatches.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
		re := lua.CheckUserData(l, 1, "regexp").(*regexp.Regexp)
		input := lua.CheckString(l, 2)
		submatches := re.FindStringSubmatch(input)

		if submatches == nil {
			l.PushNil()
			return 1
		}

		result := make(map[string]string)
		names := re.SubexpNames()

		for i, name := range names {
			if i > 0 && name != "" {
				result[name] = submatches[i]
			}
		}

		util.DeepPush(l, result)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "find_all", Signature: "(input: string) -> table|nil", Summary: "Returns all non-overlapping matches in a string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
		re := lua.CheckUserData(l, 1, "regexp").(*regexp.Regexp)
		input := lua.CheckString(l, 2)
		matches := re.FindAllString(input, -1)

		if matches == nil {
			l.PushNil()
			return 1
		}

		util.DeepPush(l, matches)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "replace", Signature: "(input: string, replacement: string) -> string", Summary: "Replaces all matches in a string with a replacement string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
		re := lua.CheckUserData(l, 1, "regexp").(*regexp.Regexp)
		input := lua.CheckString(l, 2)
		replacement := lua.CheckString(l, 3)
		result := re.ReplaceAllString(input, replacement)

		l.PushString(result)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "split", Signature: "(input: string) -> table", Summary: "Splits a string by the regex.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
		re := lua.CheckUserData(l, 1, "regexp").(*regexp.Regexp)
		input := lua.CheckString(l, 2)
		parts := re.Split(input, -1)
		util.DeepPush(l, parts)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "pattern", Signature: "() -> string", Summary: "Returns the regex pattern as a string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
		re := lua.CheckUserData(l, 1, "regexp").(*regexp.Regexp)
		l.PushString(re.String())
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "find", Signature: "(input: string) -> string", Summary: "Returns the first match in a string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
		re := lua.CheckUserData(l, 1, "regexp").(*regexp.Regexp)
		input := lua.CheckString(l, 2)
		match := re.FindString(input)

		l.PushString(match)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "find_submatch", Signature: "(input: string) -> table|nil", Summary: "Returns the first match and its submatches.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
		re := lua.CheckUserData(l, 1, "regexp").(*regexp.Regexp)
		input := lua.CheckString(l, 2)
		submatches := re.FindStringSubmatch(input)

		if submatches == nil {
			l.PushNil()
			return 1
		}

		util.DeepPush(l, submatches)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "find_all_submatches", Signature: "(input: string) -> table|nil", Summary: "Returns all matches and their submatches.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
		re := lua.CheckUserData(l, 1, "regexp").(*regexp.Regexp)
		input := lua.CheckString(l, 2)
		submatches := re.FindAllStringSubmatch(input, -1)

		if submatches == nil {
			l.PushNil()
			return 1
		}

		util.DeepPush(l, submatches)
		return 1
	}})

	RegisterType(extension, "regexp", "A compiled Go RE2 regular expression returned by marasi.regex:compile.", funcs, func(l *lua.State) int {
		re := lua.CheckUserData(l, 1, "regexp").(*regexp.Regexp)
		l.PushString(fmt.Sprintf("Regexp { Pattern: %s, Subexpressions: %d }", re.String(), re.NumSubexp()))
		return 1
	})
}

// RegisterCookieType registers the `http.Cookie` type and its methods with the Lua state.
// This allows Lua scripts to read and modify HTTP cookies.
func cookieReadOnlyMethods() ([]APIFunction, func(l *lua.State) int) {
	funcs := []APIFunction{
		{Name: "name", Signature: "() -> string", Summary: "Returns the cookie's name.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			l.PushString(cookie.Name)
			return 1
		}},
		{Name: "value", Signature: "() -> string", Summary: "Returns the cookie's value.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			l.PushString(cookie.Value)
			return 1
		}},
		{Name: "domain", Signature: "() -> string", Summary: "Returns the cookie's domain.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			l.PushString(cookie.Domain)
			return 1
		}},
		{Name: "path", Signature: "() -> string", Summary: "Returns the cookie's path.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			l.PushString(cookie.Path)
			return 1
		}},
		{Name: "expires", Signature: "() -> number|nil", Summary: "Returns the cookie's expiration time as a Unix timestamp.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			if cookie.Expires.IsZero() {
				l.PushNil()
				return 1
			}
			l.PushNumber(float64(cookie.Expires.Unix()))
			return 1
		}},
		{Name: "secure", Signature: "() -> boolean", Summary: "Returns the cookie's Secure flag.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			l.PushBoolean(cookie.Secure)
			return 1
		}},
		{Name: "http_only", Signature: "() -> boolean", Summary: "Returns the cookie's HttpOnly flag.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			l.PushBoolean(cookie.HttpOnly)
			return 1
		}},
		{Name: "max_age", Signature: "() -> number", Summary: "Returns the cookie's Max-Age value.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			l.PushNumber(float64(cookie.MaxAge))
			return 1
		}},
		{Name: "same_site", Signature: "() -> string", Summary: "Returns the cookie's SameSite attribute.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)

			switch cookie.SameSite {
			case http.SameSiteLaxMode:
				l.PushString("lax")
			case http.SameSiteStrictMode:
				l.PushString("strict")
			case http.SameSiteNoneMode:
				l.PushString("none")
			default:
				l.PushString("default")
			}

			return 1
		}},
		{Name: "serialize", Signature: "() -> string", Summary: "Returns the cookie as a string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			l.PushString(cookie.String())
			return 1
		}},
	}
	toString := func(l *lua.State) int {
		cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
		l.PushString(cookie.String())
		return 1
	}
	return funcs, toString
}

func RegisterCookieType(extension *Runtime) {
	funcs, toString := cookieReadOnlyMethods()
	funcs = append(funcs,
		APIFunction{Name: "set_name", Signature: "(name: string)", Summary: "Sets the cookie's name.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			cookie.Name = lua.CheckString(l, 2)
			return 0
		}},
		APIFunction{Name: "set_value", Signature: "(value: string)", Summary: "Sets the cookie's value.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			cookie.Value = lua.CheckString(l, 2)
			return 0
		}},
		APIFunction{Name: "set_domain", Signature: "(domain: string)", Summary: "Sets the cookie's domain.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			cookie.Domain = lua.CheckString(l, 2)
			return 0
		}},
		APIFunction{Name: "set_path", Signature: "(path: string)", Summary: "Sets the cookie's path.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			cookie.Path = lua.CheckString(l, 2)
			return 0
		}},
		APIFunction{Name: "set_expires", Signature: "(timestamp: number)", Summary: "Sets the cookie's expiration time from a Unix timestamp.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			timestamp := lua.CheckNumber(l, 2)

			cookie.Expires = time.Unix(int64(timestamp), 0)
			return 0
		}},
		APIFunction{Name: "set_secure", Signature: "(secure: boolean)", Summary: "Sets the cookie's Secure flag.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			cookie.Secure = l.ToBoolean(2)
			return 0
		}},
		APIFunction{Name: "set_http_only", Signature: "(httpOnly: boolean)", Summary: "Sets the cookie's HttpOnly flag.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			cookie.HttpOnly = l.ToBoolean(2)
			return 0
		}},
		APIFunction{Name: "set_max_age", Signature: "(maxAge: number)", Summary: "Sets the cookie's Max-Age value.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			maxAge := lua.CheckNumber(l, 2)

			cookie.MaxAge = int(maxAge)
			return 0
		}},
		APIFunction{Name: "set_same_site", Signature: "(sameSite: string)", Summary: "Sets the cookie's SameSite attribute. sameSite is \"lax\", \"strict\", \"none\", or \"default\".", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			cookie := lua.CheckUserData(l, 1, "cookie").(*http.Cookie)
			sameSite := strings.ToLower(lua.CheckString(l, 2))

			switch sameSite {
			case "lax":
				cookie.SameSite = http.SameSiteLaxMode
			case "strict":
				cookie.SameSite = http.SameSiteStrictMode
			case "none":
				cookie.SameSite = http.SameSiteNoneMode
			default:
				cookie.SameSite = http.SameSiteDefaultMode
			}
			return 0
		}},
	)
	RegisterType(extension, "cookie", "An HTTP cookie, from request:cookie(name), response:cookies(), or marasi.utils:cookie(name, value).", funcs, toString)
}

func headerReadOnlyMethods() ([]APIFunction, func(l *lua.State) int) {
	funcs := []APIFunction{
		{Name: "get", Signature: "(key: string) -> string|nil", Summary: "Returns the first value associated with the given key.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			header, _ := checkHeaderHandle(l, 1)
			key := lua.CheckString(l, 2)

			value := header.Get(key)
			if value == "" {
				l.PushNil()
				return 1
			}
			l.PushString(value)
			return 1
		}},
		{Name: "values", Signature: "(key: string) -> table|nil", Summary: "Returns all values associated with the given key.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			header, _ := checkHeaderHandle(l, 1)
			key := lua.CheckString(l, 2)

			values := header.Values(key)

			if values == nil {
				l.PushNil()
				return 1
			}

			util.DeepPush(l, values)
			return 1
		}},
		{Name: "to_table", Signature: "() -> table", Summary: "Returns the headers as a Lua table.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			header, _ := checkHeaderHandle(l, 1)
			util.DeepPush(l, *header)
			return 1
		}},
		{Name: "has", Signature: "(key: string) -> boolean", Summary: "Checks if a header with the given key exists.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			header, _ := checkHeaderHandle(l, 1)
			key := lua.CheckString(l, 2)
			if value := header.Get(key); value != "" {
				l.PushBoolean(true)
			} else {
				l.PushBoolean(false)
			}
			return 1
		}},
	}
	toString := func(l *lua.State) int {
		header, _ := checkHeaderHandle(l, 1)
		var builder strings.Builder

		err := header.Write(&builder)
		if err != nil {
			l.PushString(fmt.Sprintf("%v", *header))
		} else {
			l.PushString(strings.TrimSpace(builder.String()))
		}
		return 1
	}
	return funcs, toString
}

// RegisterHeaderType registers the `http.Header` type and its methods with the Lua state.
// This allows Lua scripts to read and modify HTTP headers.
func RegisterHeaderType(extension *Runtime) {
	funcs, toString := headerReadOnlyMethods()
	funcs = append(funcs,
		APIFunction{Name: "set", Signature: "(key: string, value: string)", Summary: "Sets the header entries associated with key to the single element value. It replaces any existing values associated with key. Requires hooks:write on live hook req/res handles, network on RequestBuilder handles (keeping builder cookies in sync when editing Cookie), and no permission on detached handles.", VM: VMBoth, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			header, _, builder := checkHeaderTarget(l, 1)
			key := lua.CheckString(l, 2)
			value := lua.CheckString(l, 3)

			if key == "" {
				lua.ArgumentError(l, 2, "header key cannot be empty")
				return 0
			}

			if builder != nil {
				builder.setHeader(key, value)
			} else {
				header.Set(key, value)
			}
			return 0
		}},
		APIFunction{Name: "add", Signature: "(key: string, value: string)", Summary: "Adds the key, value pair to the header. It appends to any existing values associated with key. Requires hooks:write on live hook req/res handles, network on RequestBuilder handles (keeping builder cookies in sync when editing Cookie), and no permission on detached handles.", VM: VMBoth, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			header, _, builder := checkHeaderTarget(l, 1)
			key := lua.CheckString(l, 2)
			value := lua.CheckString(l, 3)

			if key == "" {
				lua.ArgumentError(l, 2, "header key cannot be empty")
				return 0
			}

			if builder != nil {
				builder.addHeader(key, value)
			} else {
				header.Add(key, value)
			}
			return 0
		}},
		APIFunction{Name: "delete", Signature: "(key: string)", Summary: "Deletes the values associated with key. Requires hooks:write on live hook req/res handles, network on RequestBuilder handles (clearing builder cookies when deleting Cookie), and no permission on detached handles.", VM: VMBoth, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			header, _, builder := checkHeaderTarget(l, 1)
			key := lua.CheckString(l, 2)
			if builder != nil {
				builder.deleteHeader(key)
			} else {
				header.Del(key)
			}
			return 0
		}},
	)
	RegisterType(extension, "header", "HTTP headers, from request:headers(), response:headers(), or RequestBuilder:headers(). Mutating live hook handles requires hooks:write; mutating RequestBuilder handles requires network and keeps builder cookies in sync when editing Cookie.", funcs, toString)
}

func urlReadOnlyMethods() ([]APIFunction, func(l *lua.State) int) {
	funcs := []APIFunction{
		{Name: "string", Signature: "() -> string", Summary: "Returns the URL as a string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			u, _ := checkURLHandle(l, 1)
			l.PushString(u.String())
			return 1
		}},
		{Name: "scheme", Signature: "() -> string", Summary: "Returns the URL's scheme.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			u, _ := checkURLHandle(l, 1)
			l.PushString(u.Scheme)
			return 1
		}},
		{Name: "host", Signature: "() -> string", Summary: "Returns the URL's host.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			u, _ := checkURLHandle(l, 1)
			l.PushString(u.Host)
			return 1
		}},
		{Name: "path", Signature: "() -> string", Summary: "Returns the URL's path.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			u, _ := checkURLHandle(l, 1)
			l.PushString(u.Path)
			return 1
		}},
		{Name: "query", Signature: "() -> string", Summary: "Returns the URL's raw query string.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			u, _ := checkURLHandle(l, 1)
			l.PushString(u.RawQuery)
			return 1
		}},
		{Name: "get_param", Signature: "(key: string) -> string|nil", Summary: "Returns the first value for the given query parameter.", VM: VMBoth, Effect: EffectPure, Function: func(l *lua.State) int {
			u, _ := checkURLHandle(l, 1)
			key := lua.CheckString(l, 2)
			val := u.Query().Get(key)
			if val == "" {
				l.PushNil()
				return 1
			}
			l.PushString(val)
			return 1
		}},
	}
	toString := func(l *lua.State) int {
		u, _ := checkURLHandle(l, 1)
		l.PushString(u.String())
		return 1
	}
	return funcs, toString
}

// RegisterURLType registers the `url.URL` type and its methods with the Lua state.
// This allows direct modification of the request URL without needing to re-set it.
func RegisterURLType(extension *Runtime) {
	funcs, toString := urlReadOnlyMethods()
	funcs = append(funcs,
		APIFunction{Name: "set_scheme", Signature: "(scheme: string)", Summary: "Sets the URL's scheme. Requires hooks:write on live hook req/res handles, network on RequestBuilder handles, and no permission on detached marasi.utils:url handles.", VM: VMBoth, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			u, _ := checkURLHandle(l, 1)
			scheme := lua.CheckString(l, 2)
			u.Scheme = scheme
			return 0
		}},
		APIFunction{Name: "set_host", Signature: "(host: string)", Summary: "Sets the URL's host. Requires hooks:write on live hook req/res handles, network on RequestBuilder handles, and no permission on detached marasi.utils:url handles.", VM: VMBoth, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			u, _ := checkURLHandle(l, 1)
			host := lua.CheckString(l, 2)
			u.Host = host
			return 0
		}},
		APIFunction{Name: "set_path", Signature: "(path: string)", Summary: "Sets the URL's path. Requires hooks:write on live hook req/res handles, network on RequestBuilder handles, and no permission on detached marasi.utils:url handles.", VM: VMBoth, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			u, _ := checkURLHandle(l, 1)
			path := lua.CheckString(l, 2)
			u.Path = path
			return 0
		}},
		APIFunction{Name: "set_query", Signature: "(query: string)", Summary: "Sets the URL's raw query string. Requires hooks:write on live hook req/res handles, network on RequestBuilder handles, and no permission on detached marasi.utils:url handles.", VM: VMBoth, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			u, _ := checkURLHandle(l, 1)
			query := lua.CheckString(l, 2)
			u.RawQuery = query
			return 0
		}},
		APIFunction{Name: "set_param", Signature: "(key: string, value: string)", Summary: "Sets a query parameter to a single value. Requires hooks:write on live hook req/res handles, network on RequestBuilder handles, and no permission on detached marasi.utils:url handles.", VM: VMBoth, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			u, _ := checkURLHandle(l, 1)
			key := lua.CheckString(l, 2)
			value := lua.CheckString(l, 3)

			q := u.Query()
			q.Set(key, value)
			u.RawQuery = q.Encode()
			return 0
		}},
		APIFunction{Name: "del_param", Signature: "(key: string)", Summary: "Deletes a query parameter. Requires hooks:write on live hook req/res handles, network on RequestBuilder handles, and no permission on detached marasi.utils:url handles.", VM: VMBoth, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			u, _ := checkURLHandle(l, 1)
			key := lua.CheckString(l, 2)

			q := u.Query()
			q.Del(key)
			u.RawQuery = q.Encode()
			return 0
		}},
	)
	RegisterType(extension, "url", "A parsed URL, from request:url(), response:url(), RequestBuilder:url(), or marasi.utils:url(raw). Mutating live hook handles requires hooks:write; mutating RequestBuilder handles requires network; marasi.utils:url handles need no permission.", funcs, toString)
}

// protocolName is the name of the protocol of a message with HTTP major
// version major, as the protocol columns record it: h2 for HTTP/2,
// http/1.1 otherwise.
func protocolName(major int) string {
	if major == 2 {
		return domain.ProtocolHTTP2
	}
	return domain.ProtocolHTTP1
}

func requestReadOnlyMethods() ([]APIFunction, func(l *lua.State) int) {
	funcs := []APIFunction{
		{Name: "id", Signature: "() -> string|nil", Summary: "Returns the request's unique ID.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			if hookReq.ID != uuid.Nil {
				l.PushString(hookReq.ID.String())
				return 1
			}
			l.PushNil()
			return 1
		}},
		{Name: "method", Signature: "() -> string", Summary: "Returns the request's method.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			l.PushString(hookReq.Request.Method)
			return 1
		}},
		{Name: "url", Signature: "() -> url", Summary: "Returns the request's URL object.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, scope := checkRequestHandle(l, 1)
			pushURLHandle(l, hookReq.Request.URL, scope)
			return 1
		}},
		{Name: "path", Signature: "() -> string", Summary: "Returns the request's path.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			l.PushString(hookReq.Request.URL.Path)
			return 1
		}},
		{Name: "host", Signature: "() -> string", Summary: "Returns the request's host.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			l.PushString(hookReq.Request.Host)
			return 1
		}},
		{Name: "scheme", Signature: "() -> string", Summary: "Returns the request's scheme.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			l.PushString(hookReq.Request.URL.Scheme)
			return 1
		}},
		{Name: "proto", Signature: "() -> string", Summary: "Returns the request's protocol.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			l.PushString(hookReq.Request.Proto)
			return 1
		}},
		{Name: "protocol", Signature: "() -> string", Summary: "Returns the request's protocol on the client leg, http/1.1 or h2. Read-only.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			l.PushString(protocolName(hookReq.Request.ProtoMajor))
			return 1
		}},
		{Name: "remote_addr", Signature: "() -> string", Summary: "Returns the remote address of the client.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			l.PushString(hookReq.Request.RemoteAddr)
			return 1
		}},
		{Name: "body", Signature: "() -> string", Summary: "Returns the request's body as a string.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			req := hookReq.Request

			if req.Body == nil {
				l.PushString("")
				return 1
			}

			bodyBytes, err := io.ReadAll(req.Body)
			if err != nil {
				lua.Errorf(l, "reading body : %s", err.Error())
				return 0
			}

			req.Body = io.NopCloser(bytes.NewReader(bodyBytes))

			l.PushString(string(bodyBytes))
			return 1
		}},
		{Name: "headers", Signature: "() -> header", Summary: "Returns the request's headers.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, scope := checkRequestHandle(l, 1)
			pushHeaderHandle(l, &hookReq.Request.Header, scope)
			return 1
		}},
		{Name: "content_type", Signature: "() -> string", Summary: "Returns the request's Content-Type.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			req := hookReq.Request
			ct := req.Header.Get("Content-Type")
			if ct == "" {
				l.PushString("")
				return 1
			}

			mediaType, _, err := mime.ParseMediaType(ct)
			if err != nil {
				l.PushString(ct)
			} else {
				l.PushString(mediaType)
			}
			return 1
		}},
		{Name: "cookie", Signature: "(name: string) -> cookie|nil", Summary: "Returns a specific cookie from the request.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			req := hookReq.Request
			name := lua.CheckString(l, 2)

			cookie, err := req.Cookie(name)
			if errors.Is(err, http.ErrNoCookie) {
				l.PushNil()
				return 1
			}
			if err != nil {
				lua.Errorf(l, "getting cookie : %s", err.Error())
				return 0
			}

			l.PushUserData(cookie)
			lua.SetMetaTableNamed(l, "cookie")
			return 1
		}},
		{Name: "cookies", Signature: "() -> table", Summary: "Returns all cookies from the request.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			return pushCookies(l, hookReq.Request.Cookies())
		}},
		{Name: "metadata", Signature: "() -> table|nil", Summary: "Returns the request's metadata.", VM: VMBoth, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)

			if metadata := hookReq.Metadata; metadata != nil {
				util.DeepPush(l, metadata)
				return 1
			}

			l.PushNil()
			return 1
		}},
	}
	toString := func(l *lua.State) int {
		hookReq, _ := checkRequestHandle(l, 1)
		req := hookReq.Request

		id := "unknown"
		if hookReq.ID != uuid.Nil {
			id = hookReq.ID.String()
		}

		l.PushString(fmt.Sprintf(
			"Request { ID: %s, Method: %s, URL: %s, Proto: %s, Remote: %s, Length: %d }",
			id,
			req.Method,
			req.URL.String(),
			req.Proto,
			req.RemoteAddr,
			req.ContentLength,
		))
		return 1
	}
	return funcs, toString
}

// RegisterRequestType registers the `http.Request` type and its methods with the Lua state.
// This allows Lua scripts to read and modify incoming HTTP requests.
func RegisterRequestType(extension *Runtime) {
	funcs, toString := requestReadOnlyMethods()
	funcs = append(funcs,
		APIFunction{Name: "set_host", Signature: "(host: string)", Summary: "Sets the request's host.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			req := hookReq.Request
			newHost := lua.CheckString(l, 2)

			if metadata := hookReq.Metadata; metadata != nil {
				if _, exists := metadata["original_host_header"]; !exists {
					metadata["original_host_header"] = req.Host
				}
				metadata["override_host_header"] = newHost
			}

			req.Host = newHost
			return 0
		}},
		APIFunction{Name: "set_body", Signature: "(body: string)", Summary: "Sets the request's body.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			req := hookReq.Request
			body := lua.CheckString(l, 2)

			req.Body = io.NopCloser(bytes.NewBufferString(body))
			// The proxy frames the body from its final bytes; set_body sets
			// no framing header. ContentLength is for net/http writers.
			req.ContentLength = int64(len(body))
			return 0
		}},
		APIFunction{Name: "set_cookie", Signature: "(cookie: cookie)", Summary: "Adds or replaces a cookie in the request.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			req := hookReq.Request
			newCookie := lua.CheckUserData(l, 2, "cookie").(*http.Cookie)

			cookies := replaceCookie(req.Cookies(), newCookie)

			req.Header.Del("Cookie")
			for _, c := range cookies {
				req.AddCookie(c)
			}

			return 0
		}},
		APIFunction{Name: "set_cookies", Signature: "(cookies: table)", Summary: "Replaces all cookies in the request.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			req := hookReq.Request
			cookies := cookiesArgument(l)

			req.Header.Del("Cookie")
			for _, c := range cookies {
				req.AddCookie(c)
			}
			return 0
		}},
		APIFunction{Name: "set_metadata", Signature: "(metadata: table)", Summary: "Replaces this rig's metadata on the request.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectWrite, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)

			metadata := hookReq.Metadata
			if metadata == nil {
				lua.Errorf(l, "request missing metadata")
				return 0
			}

			metadata[extension.metadataKey(l)] = dropNilMembers(checkMetadata(l, 2))
			return 0
		}},
		APIFunction{Name: "set_highlight", Signature: "(highlight: integer|nil)", Summary: "Sets this pair's highlight (1 to 8) or clears it (nil), persisted atomically during capture.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectWrite, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			hookReq.setHighlight(checkHighlightArg(l, 2))
			return 0
		}},
		APIFunction{Name: "drop", Signature: "()", Summary: "Marks the request to be dropped by the proxy.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			hookReq.drop()
			return 0
		}},
		APIFunction{Name: "skip", Signature: "()", Summary: "Forwards the request without running later rigs or Checkpoint. A skipped request is not stored.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			hookReq, _ := checkRequestHandle(l, 1)
			hookReq.skip()
			return 0
		}},
	)
	RegisterType(extension, "req", "An HTTP request, passed to the request hook or returned by res:request().", funcs, toString)
}

func webSocketMessageReadOnlyMethods() ([]APIFunction, func(l *lua.State) int) {
	funcs := []APIFunction{
		{Name: "id", Signature: "() -> string", Summary: "Returns the message's UUID.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			l.PushString(message.ID.String())
			return 1
		}},
		{Name: "connection_id", Signature: "() -> string", Summary: "Returns the UUID of the WebSocket connection that carried the message.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			l.PushString(message.ConnectionID.String())
			return 1
		}},
		{Name: "request_id", Signature: "() -> string", Summary: "Returns the UUID of the upgrade request that opened the connection.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			l.PushString(message.RequestID.String())
			return 1
		}},
		{Name: "direction", Signature: "() -> string", Summary: "Returns the side that sent the message: \"client\" or \"server\".", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			l.PushString(message.Direction)
			return 1
		}},
		{Name: "opcode", Signature: "() -> integer", Summary: "Returns the WebSocket opcode, such as 1 for text or 2 for binary.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			l.PushInteger(message.Opcode)
			return 1
		}},
		{Name: "payload", Signature: "() -> string", Summary: "Returns the message payload.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			l.PushString(string(message.Payload))
			return 1
		}},
		{Name: "length", Signature: "() -> integer", Summary: "Returns the payload length in bytes.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			l.PushInteger(len(message.Payload))
			return 1
		}},
		{Name: "frame_count", Signature: "() -> integer", Summary: "Returns how many frames carried the message on the wire.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			l.PushInteger(message.FrameCount)
			return 1
		}},
		{Name: "compressed", Signature: "() -> boolean", Summary: "Reports whether the message was compressed with permessage-deflate on the wire. payload() is always uncompressed.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			l.PushBoolean(message.Compressed)
			return 1
		}},
		{Name: "is_binary", Signature: "() -> boolean", Summary: "Reports whether the message is binary.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			l.PushBoolean(message.IsBinary())
			return 1
		}},
		{Name: "metadata", Signature: "() -> table", Summary: "Returns the message metadata, keyed by rig name.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			util.DeepPush(l, message.Metadata)
			return 1
		}},
	}
	toString := func(l *lua.State) int {
		message, _ := checkWebSocketMessageHandle(l, 1)
		l.PushString(fmt.Sprintf(
			"WebSocketMessage { ID: %s, ConnectionID: %s, Direction: %s, Opcode: %d, Length: %d }",
			message.ID,
			message.ConnectionID,
			message.Direction,
			message.Opcode,
			len(message.Payload),
		))
		return 1
	}
	return funcs, toString
}

// RegisterWebSocketMessageType registers the websocket Message type and its methods with the Lua state.
func RegisterWebSocketMessageType(extension *Runtime) {
	funcs, toString := webSocketMessageReadOnlyMethods()
	funcs = append(funcs,
		APIFunction{Name: "set_opcode", Signature: "(opcode: integer)", Summary: "Sets the WebSocket opcode.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			message.Opcode = lua.CheckInteger(l, 2)
			return 0
		}},
		APIFunction{Name: "set_payload", Signature: "(payload: string)", Summary: "Replaces the message payload.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			message.Payload = []byte(lua.CheckString(l, 2))
			return 0
		}},
		APIFunction{Name: "set_metadata", Signature: "(metadata: table)", Summary: "Merges a key-value table into this rig's metadata on the message.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectWrite, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			message.Metadata = mergeExtensionMetadata(l, extension.metadataKey(l), message.Metadata)
			return 0
		}},
		APIFunction{Name: "drop", Signature: "()", Summary: "Marks the message to be dropped instead of forwarded.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			message.Dropped = true
			return 0
		}},
		APIFunction{Name: "skip", Signature: "()", Summary: "Marks the message to skip later rigs while still forwarding it.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			message, _ := checkWebSocketMessageHandle(l, 1)
			message.Skipped = true
			return 0
		}},
	)
	RegisterType(extension, "wsmsg", "A WebSocket message, passed to the ws_message hook.", funcs, toString)
}

func responseReadOnlyMethods() ([]APIFunction, func(l *lua.State) int) {
	funcs := []APIFunction{
		{Name: "id", Signature: "() -> string|nil", Summary: "Returns the stored pair UUID for this response, in both response hooks and captured RequestBuilder responses (nil when not stored, such as out-of-scope traffic).", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			if res.Request != nil {
				if requestId, ok := core.RequestIDFromContext(res.Request.Context()); ok {
					l.PushString(requestId.String())
					return 1
				}
			}
			l.PushNil()
			return 1
		}},
		{Name: "method", Signature: "() -> string|nil", Summary: "Returns the method of the original request.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			if res.Request != nil {
				l.PushString(res.Request.Method)
				return 1
			}
			l.PushNil()
			return 1
		}},
		{Name: "url", Signature: "() -> url", Summary: "Returns the URL of the original request.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, scope := checkResponseHandle(l, 1)
			pushURLHandle(l, res.Request.URL, scope)
			return 1
		}},
		{Name: "status", Signature: "() -> string", Summary: "Returns the response's status line.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			l.PushString(res.Status)
			return 1
		}},
		{Name: "protocol", Signature: "() -> string", Summary: "Returns the response's protocol on the origin leg, http/1.1 or h2. Read-only.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			l.PushString(protocolName(res.ProtoMajor))
			return 1
		}},
		{Name: "status_code", Signature: "() -> number", Summary: "Returns the response's status code.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			l.PushInteger(res.StatusCode)
			return 1
		}},
		{Name: "length", Signature: "() -> number", Summary: "Returns the response's content length.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			l.PushInteger(int(res.ContentLength))
			return 1
		}},
		{Name: "body", Signature: "() -> string", Summary: "Returns the response's body as a string.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)

			if res.Body == nil {
				l.PushString("")
				return 1
			}

			bodyBytes, err := io.ReadAll(res.Body)
			if err != nil {
				lua.Errorf(l, "reading body : %s", err.Error())
				return 0
			}

			res.Body = io.NopCloser(bytes.NewReader(bodyBytes))

			l.PushString(string(bodyBytes))
			return 1
		}},
		{Name: "headers", Signature: "() -> header", Summary: "Returns the response's headers.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, scope := checkResponseHandle(l, 1)
			pushHeaderHandle(l, &res.Header, scope)
			return 1
		}},
		{Name: "content_type", Signature: "() -> string", Summary: "Returns the response's Content-Type.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			ct := res.Header.Get("Content-Type")
			if ct == "" {
				l.PushString("")
				return 1
			}

			mediaType, _, err := mime.ParseMediaType(ct)
			if err != nil {
				l.PushString(ct)
			} else {
				l.PushString(mediaType)
			}
			return 1
		}},
		{Name: "cookie", Signature: "(name: string) -> cookie|nil", Summary: "Returns a specific cookie from the response.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			name := lua.CheckString(l, 2)
			for _, cookie := range res.Cookies() {
				if cookie.Name == name {
					l.PushUserData(cookie)
					lua.SetMetaTableNamed(l, "cookie")
					return 1
				}
			}
			l.PushNil()
			return 1
		}},
		{Name: "cookies", Signature: "() -> table", Summary: "Returns all cookies from the response.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			return pushCookies(l, res.Cookies())
		}},
		{Name: "metadata", Signature: "() -> table|nil", Summary: "Returns the response's metadata.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)

			if metadata, ok := core.MetadataFromContext(res.Request.Context()); ok {
				util.DeepPush(l, metadata)
				return 1
			}

			l.PushNil()
			return 1
		}},
		{Name: "request", Signature: "() -> req", Summary: "Returns the original request object associated with this response.", VM: VMBoth, Effect: EffectRead, Function: func(l *lua.State) int {
			res, scope := checkResponseHandle(l, 1)
			if res.Request != nil {
				pushRequestHandle(l, requestOfResponse(res), scope)
				return 1
			}
			l.PushNil()
			return 1
		}},
	}
	toString := func(l *lua.State) int {
		res, _ := checkResponseHandle(l, 1)

		id := "unknown"
		if val := res.Request.Context().Value(core.RequestIDKey); val != nil {
			if uuidVal, ok := val.(uuid.UUID); ok {
				id = uuidVal.String()
			}
		}

		result := fmt.Sprintf(
			"Response { ID: %s, Status: %s (%d), Proto: %s, Length: %d, Headers: %d }",
			id,
			res.Status,
			res.StatusCode,
			res.Proto,
			res.ContentLength,
			len(res.Header),
		)
		l.PushString(result)
		return 1
	}
	return funcs, toString
}

// RegisterResponseType registers the `http.Response` type and its methods with the Lua state.
// This allows Lua scripts to read and modify outgoing HTTP responses.
func RegisterResponseType(extension *Runtime) {
	funcs, toString := responseReadOnlyMethods()
	funcs = append(funcs,
		APIFunction{Name: "set_status_code", Signature: "(code: number)", Summary: "Sets the response's status code.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			code := lua.CheckInteger(l, 2)

			res.StatusCode = code
			res.Status = fmt.Sprintf("%d %s", code, http.StatusText(code))
			return 0
		}},
		APIFunction{Name: "set_body", Signature: "(body: string)", Summary: "Sets the response's body.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			body := lua.CheckString(l, 2)

			res.Body = io.NopCloser(bytes.NewBufferString(body))
			// The proxy frames the body from its final bytes; set_body sets
			// no framing header. ContentLength is for net/http writers.
			res.ContentLength = int64(len(body))
			return 0
		}},
		APIFunction{Name: "set_cookie", Signature: "(cookie: cookie)", Summary: "Adds or replaces a cookie in the response.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			newCookie := lua.CheckUserData(l, 2, "cookie").(*http.Cookie)

			cookies := replaceCookie(res.Cookies(), newCookie)

			res.Header.Del("Set-Cookie")
			for _, c := range cookies {
				res.Header.Add("Set-Cookie", c.String())
			}
			return 0
		}},
		APIFunction{Name: "set_cookies", Signature: "(cookies: table)", Summary: "Replaces all cookies in the response.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			cookies := cookiesArgument(l)

			res.Header.Del("Set-Cookie")
			for _, c := range cookies {
				res.Header.Add("Set-Cookie", c.String())
			}

			return 0
		}},
		APIFunction{Name: "set_metadata", Signature: "(metadata: table)", Summary: "Replaces this rig's metadata on the response.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectWrite, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)

			metadata, ok := core.MetadataFromContext(res.Request.Context())
			if !ok {
				lua.Errorf(l, "response context missing metadata")
				return 0
			}

			metadata[extension.metadataKey(l)] = dropNilMembers(checkMetadata(l, 2))
			*res.Request = *core.ContextWithMetadata(res.Request, metadata)
			return 0
		}},
		APIFunction{Name: "set_highlight", Signature: "(highlight: integer|nil)", Summary: "Sets this pair's highlight (1 to 8) or clears it (nil), persisted atomically during capture.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectWrite, Function: func(l *lua.State) int {
			res, scope := checkResponseHandle(l, 1)
			if vm := vmFromLua(l); vm != nil && !scope.isLive() {
				lua.Errorf(l, "set_highlight is only valid on a proxied response")
				return 0
			}
			if res.Request == nil {
				lua.Errorf(l, "response missing request context")
				return 0
			}
			h := checkHighlightArg(l, 2)
			*res.Request = *core.ContextWithHighlight(res.Request, h)
			return 0
		}},
		APIFunction{Name: "drop", Signature: "()", Summary: "Marks the response to be dropped by the proxy.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			res.Request = core.ContextWithDropFlag(res.Request, true)
			return 0
		}},
		APIFunction{Name: "skip", Signature: "()", Summary: "Forwards the response without running later rigs or Checkpoint. A skipped response is not stored.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			res, _ := checkResponseHandle(l, 1)
			res.Request = core.ContextWithSkipFlag(res.Request, true)
			return 0
		}},
	)
	RegisterType(extension, "res", "An HTTP response, passed to the response hook or returned by RequestBuilder:send().", funcs, toString)
}

// RegisterRequestBuilderType registers the `RequestBuilder` type and its methods with the Lua state.
// This allows Lua scripts to construct and send new HTTP requests from within an extension.
func RegisterRequestBuilderType(extension *Runtime) {
	var funcs []APIFunction
	funcs = append(funcs, APIFunction{Name: "method", Signature: "() -> string", Summary: "Returns the request builder's method.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		l.PushString(builder.method)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "set_method", Signature: "(method: string) -> RequestBuilder", Summary: "Sets the request builder's method.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		method := lua.CheckString(l, 2)

		if method == "" {
			lua.ArgumentError(l, 2, "HTTP method cannot be empty")
			return 0
		}
		builder.method = strings.ToUpper(method)
		l.PushValue(1)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "url", Signature: "() -> url", Summary: "Returns the request builder's URL object.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		pushBuilderURLHandle(l, builder.url)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "set_url", Signature: "(url: string|url) -> RequestBuilder", Summary: "Sets the request builder's URL.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)

		if l.IsString(2) {
			urlStr := lua.CheckString(l, 2)
			if urlStr == "" {
				lua.ArgumentError(l, 2, "URL cannot be empty")
				return 0
			}
			parsed, err := url.Parse(urlStr)
			if err != nil {
				lua.ArgumentError(l, 2, fmt.Sprintf("invalid URL: %v", err))
				return 0
			}
			builder.url = parsed
			l.PushValue(1)
			return 1
		}
		u, _ := checkURLHandle(l, 2)

		newUrl := *u
		builder.url = &newUrl
		l.PushValue(1)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "body", Signature: "() -> string", Summary: "Returns the request builder's body.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		l.PushString(builder.body)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "set_body", Signature: "(body: string) -> RequestBuilder", Summary: "Sets the request builder's body.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		builder.body = lua.CheckString(l, 2)
		l.PushValue(1)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "headers", Signature: "() -> header", Summary: "Returns the request builder's headers.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		pushBuilderHeaderHandle(l, builder)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "set_headers", Signature: "(headers: header) -> RequestBuilder", Summary: "Sets the request builder's headers, keeping builder cookies synchronized.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		header, _, srcBuilder := checkHeaderTarget(l, 2)
		builder.headers = header.Clone()
		builder.cookies = make([]*http.Cookie, 0)
		if srcBuilder != nil {
			for _, c := range srcBuilder.cookies {
				cookieCopy := *c
				builder.cookies = append(builder.cookies, &cookieCopy)
			}
		}
		builder.takeCookies()
		l.PushValue(1)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "set_header", Signature: "(name: string, value: string) -> RequestBuilder", Summary: "Sets a header on the request builder, replacing any existing values. Setting Cookie also replaces builder cookies.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		name := lua.CheckString(l, 2)
		value := lua.CheckString(l, 3)

		if name == "" {
			lua.ArgumentError(l, 2, "header name cannot be empty")
			return 0
		}

		builder.setHeader(name, value)
		l.PushValue(1)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "add_header", Signature: "(name: string, value: string) -> RequestBuilder", Summary: "Adds a header to the request builder. Adding Cookie appends to builder cookies.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		name := lua.CheckString(l, 2)
		value := lua.CheckString(l, 3)

		if name == "" {
			lua.ArgumentError(l, 2, "header name cannot be empty")
			return 0
		}

		builder.addHeader(name, value)
		l.PushValue(1)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "delete_header", Signature: "(name: string) -> RequestBuilder", Summary: "Deletes a header from the request builder. Deleting Cookie also clears builder cookies.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		name := lua.CheckString(l, 2)

		if name == "" {
			lua.ArgumentError(l, 2, "header name cannot be empty")
			return 0
		}

		builder.deleteHeader(name)
		l.PushValue(1)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "set_follow_redirects", Signature: "(enabled: boolean) -> RequestBuilder", Summary: "Controls whether HTTP redirects (3xx responses) are followed automatically. Defaults to false.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		lua.CheckType(l, 2, lua.TypeBoolean)
		builder.followRedirects = l.ToBoolean(2)
		l.PushValue(1)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "cookies", Signature: "() -> table", Summary: "Returns the request builder's cookies.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		return pushCookies(l, builder.cookies)
	}})

	funcs = append(funcs, APIFunction{Name: "set_cookie", Signature: "(cookie: cookie) -> RequestBuilder", Summary: "Adds or replaces a cookie in the request builder.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		c := lua.CheckUserData(l, 2, "cookie").(*http.Cookie)

		cookieCopy := *c
		builder.cookies = replaceCookie(builder.cookies, &cookieCopy)

		l.PushValue(1)
		return 1
	}})
	funcs = append(funcs, APIFunction{Name: "set_cookies", Signature: "(cookies: table) -> RequestBuilder", Summary: "Replaces all cookies in the request builder.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		builder.headers.Del("Cookie")
		builder.cookies = cookiesArgument(l)
		for i, c := range builder.cookies {
			cookieCopy := *c
			builder.cookies[i] = &cookieCopy
		}

		l.PushValue(1)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "metadata", Signature: "() -> table", Summary: "Returns the request builder's metadata.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)
		util.DeepPush(l, builder.metadata)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "set_metadata", Signature: "(metadata: table) -> RequestBuilder", Summary: "Sets the request builder's metadata.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectPure, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)

		builder.metadata = checkMetadata(l, 2)
		l.PushValue(1)
		return 1
	}})

	funcs = append(funcs, APIFunction{Name: "send", Signature: "() -> res|nil, string|nil", Summary: "Sends the request and waits for the response. On failure, returns nil and an error message.", VM: VMRoutes, Permission: domain.PermissionNetwork, Effect: EffectNetwork, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)

		if builder.method == "" || builder.url.String() == "" {
			lua.Errorf(l, "method and url must be set before sending the request")
			return 0
		}

		nextChain := extension.nextSenderChain(l)
		if len(nextChain) > core.MaxExtensionChainDepth {
			lua.Errorf(l, "extension sender chain depth exceeds maximum of %d", core.MaxExtensionChainDepth)
			return 0
		}

		reqCtx := core.WithExtensionOrigin(extension.currentContext(l))
		req, err := http.NewRequestWithContext(reqCtx, builder.method, builder.url.String(), strings.NewReader(builder.body))
		if err != nil {
			lua.Errorf(l, "creating new request : %s", err.Error())
			return 0
		}
		if err := builder.prepare(req, extension.currentInstallationID(l).String(), nextChain); err != nil {
			l.PushNil()
			l.PushString(err.Error())
			return 2
		}

		resp, err := builder.httpClient().Do(req)
		if err != nil {
			l.PushNil()
			l.PushString(fmt.Sprintf("sending request: %v", err))
			return 2
		}
		defer resp.Body.Close()

		responseBody, err := io.ReadAll(resp.Body)
		if err != nil {
			l.PushNil()
			l.PushString(fmt.Sprintf("reading response: %v", err))
			return 2
		}
		responseBody = decodeRequestBuilderResponse(req, resp, responseBody)
		resp.Body = io.NopCloser(bytes.NewReader(responseBody))

		l.PushUserData(resp)
		lua.SetMetaTableNamed(l, "res")
		l.PushNil()
		return 2
	}})

	funcs = append(funcs, APIFunction{Name: "send_async", Signature: "(callback?: function)", Summary: "Sends the request without waiting (capped at 32 concurrent in-flight requests per rig). The callback receives the response and nil, or nil and an error message.", VM: VMBoth, Permission: domain.PermissionNetwork, Effect: EffectNetwork, Function: func(l *lua.State) int {
		builder := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)

		if builder.method == "" || builder.url.String() == "" {
			lua.Errorf(l, "method and url must be set before sending the request")
			return 0
		}
		if !l.IsNoneOrNil(2) && !l.IsFunction(2) {
			lua.ArgumentError(l, 2, "expected function")
			return 0
		}

		nextChain := extension.nextSenderChain(l)
		if len(nextChain) > core.MaxExtensionChainDepth {
			lua.Errorf(l, "extension sender chain depth exceeds maximum of %d", core.MaxExtensionChainDepth)
			return 0
		}

		vm := vmFromLua(l)
		if !extension.tryAcquireAsyncSlot(vm) {
			lua.Errorf(l, "too many concurrent send_async requests (limit %d)", MaxConcurrentAsyncRequests)
			return 0
		}

		var callbackKey string
		if l.IsFunction(2) && vm != nil && vm.gen != nil {
			callbackKey = fmt.Sprintf("marasi_cb_%d", atomic.AddUint64(&globalCallbackCounter, 1))
			l.PushValue(2)
			l.SetField(lua.RegistryIndex, callbackKey)
		}

		ctx := extension.parentExecutionContext()
		if vm != nil && vm.gen != nil && vm.gen.ctx != nil {
			ctx = vm.gen.ctx
		}
		if ctx == nil {
			ctx = context.Background()
		}
		logSource := ExtensionLogSourceHook
		if vm != nil && vm.kind == VMRoutes {
			logSource = ExtensionLogSourceRoute
		}
		// Built now, so later changes to the builder do not reach it.
		req, err := http.NewRequestWithContext(core.WithExtensionOrigin(ctx), builder.method, builder.url.String(), strings.NewReader(builder.body))
		if err == nil {
			err = builder.prepare(req, extension.currentInstallationID(l).String(), nextChain)
		}
		client := builder.httpClient()
		release := func() {}
		if extension.TrackExecution != nil {
			release = extension.TrackExecution()
		}
		extension.asyncExecutions.Add(1)

		go func() {
			defer extension.releaseAsyncSlot(vm)
			defer extension.asyncExecutions.Done()
			defer release()
			var resp *http.Response
			if err == nil {
				resp, err = client.Do(req)
			}
			if resp != nil {
				defer resp.Body.Close()
			}
			if err == nil && callbackKey != "" {
				// Read the body before taking the VM lock.
				bodyBytes, readErr := io.ReadAll(resp.Body)
				if readErr != nil {
					err = fmt.Errorf("reading body: %w", readErr)
				} else {
					bodyBytes = decodeRequestBuilderResponse(req, resp, bodyBytes)
					resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))
				}
			}

			if callbackKey != "" {
				if vm == nil || vm.gen == nil {
					return
				}
				// send_async concurrency is already bounded by MaxConcurrentAsyncRequests (32);
				// bypass the 16-waiter RPC queue so simultaneous completions never drop callbacks.
				unlock, lockErr := vm.lock.acquireUnbounded(ctx, contextDone(vm.gen.ctx))
				if lockErr != nil {
					return
				}
				defer unlock()
				defer func() {
					l.PushNil()
					l.SetField(lua.RegistryIndex, callbackKey)
				}()
				if ctx.Err() != nil || extension.currentGeneration() != vm.gen {
					return
				}
				budget := extension.routesBudget()
				if vm.kind == VMHooks {
					budget = extension.hooksBudget()
				}
				cbCtx, cbCancel := context.WithTimeout(core.WithExtensionChain(ctx, nextChain), budget)
				defer cbCancel()
				defer extension.beginVMExecution(cbCtx, vm, false)()

				top := l.Top()
				defer l.SetTop(top)

				l.Field(lua.RegistryIndex, callbackKey)

				if l.IsFunction(-1) {
					if err != nil {
						l.PushNil()
						l.PushString(err.Error())
					} else {
						l.PushUserData(resp)
						lua.SetMetaTableNamed(l, "res")
						l.PushNil()
					}

					var callbackErr error
					callErr := l.ProtectedCall(2, 0, 0)
					wasInterrupted := (vm != nil && vm.active != nil && vm.active.interrupted) || (cbCtx != nil && cbCtx.Err() != nil)
					if callErr != nil {
						callbackErr = popLuaError(l, callErr)
					} else if wasInterrupted && ctx.Err() == nil && cbCtx != nil {
						callbackErr = cbCtx.Err()
					}
					// A callback the closing or reloading extension interrupted did not fail.
					if callbackErr != nil && ctx.Err() == nil {
						extension.logCallbackError(logSource, callbackErr)
					}
				}
			}
		}()
		return 0
	}})

	RegisterType(extension, "RequestBuilder", "Builds and sends a new HTTP request, from marasi:request_builder().", funcs, func(l *lua.State) int {
		rb := lua.CheckUserData(l, 1, "RequestBuilder").(*RequestBuilder)

		var cookies []string
		for _, c := range rb.cookies {
			cookies = append(cookies, c.String())
		}

		view := struct {
			Method   string
			URL      string
			Headers  http.Header
			Cookies  []string
			Body     string
			Metadata map[string]any
		}{
			Method:   rb.method,
			URL:      rb.url.String(),
			Headers:  rb.headers,
			Cookies:  cookies,
			Body:     rb.body,
			Metadata: rb.metadata,
		}

		l.PushString(fmt.Sprintf("%+v", view))
		return 1

	})
}
