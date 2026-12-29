package extensions

import (
	"strings"

	"github.com/tfkr-ae/marasi/domain"
)

// Kinds of APIItem.
const (
	APIKindHooks    = "hooks"
	APIKindHook     = "hook"
	APIKindActions  = "actions"
	APIKindEvents   = "events"
	APIKindEvent    = "event"
	APIKindGlobal   = "global"
	APIKindLibrary  = "library"
	APIKindFunction = "function"
	APIKindType     = "type"
	APIKindMethod   = "method"
)

// APIItem is one named part of the reference, as "marasi rig api NAME --json"
// and the MCP tool rig_api return it.
type APIItem struct {
	Kind        string                       `json:"kind"`
	Name        string                       `json:"name"`
	Signature   string                       `json:"signature,omitempty"`
	Summary     string                       `json:"summary,omitempty"`
	VM          VMScope                      `json:"vm,omitempty"`
	Permission  domain.ExtensionPermission   `json:"permission,omitempty"`
	Permissions []domain.ExtensionPermission `json:"permissions,omitempty"`
	Effect      Effect                       `json:"effect,omitempty"`
	Entries     []Entry                      `json:"entries,omitempty"`
	// Libraries names the sub-libraries of a library.
	Libraries []string `json:"libraries,omitempty"`
}

func itemFromEntry(kind, name string, entry Entry) APIItem {
	return APIItem{
		Kind:        kind,
		Name:        name,
		Signature:   entry.Signature,
		Summary:     entry.Summary,
		VM:          entry.VM,
		Permission:  entry.Permission,
		Permissions: entry.Permissions,
		Effect:      entry.Effect,
	}
}

// Find returns the part of the reference called name: "hooks", "actions",
// "events", or a hook, event, global, library, function, type or method. A
// function or method name splits at its last . or :.
func (ref APIReference) Find(name string) (APIItem, bool) {
	if name == "hooks" {
		return APIItem{Kind: APIKindHooks, Name: name, Entries: ref.Hooks}, true
	}
	for _, hook := range ref.Hooks {
		if hook.Name == name {
			return itemFromEntry(APIKindHook, hook.Name, hook), true
		}
	}
	if name == "actions" {
		return APIItem{Kind: APIKindActions, Name: name, Entries: ref.Actions}, true
	}
	if name == "events" {
		return APIItem{Kind: APIKindEvents, Name: name, Entries: ref.Events}, true
	}
	if event, ok := findEntry(ref.Events, name); ok {
		return itemFromEntry(APIKindEvent, event.Name, event), true
	}
	for _, global := range ref.Globals {
		if global.Name == name {
			return itemFromEntry(APIKindGlobal, global.Name, global), true
		}
	}
	for _, library := range ref.Libraries {
		if library.Name == name {
			return APIItem{Kind: APIKindLibrary, Name: library.Name, Entries: library.Functions, Libraries: ref.subLibraries(library.Name)}, true
		}
	}
	if libraries := ref.subLibraries(name); len(libraries) > 0 {
		return APIItem{Kind: APIKindLibrary, Name: name, Libraries: libraries}, true
	}
	for _, typ := range ref.Types {
		if typ.Name == name {
			return APIItem{Kind: APIKindType, Name: typ.Name, Summary: typ.Summary, Entries: typ.Methods}, true
		}
	}
	// A function or method name splits at its last . or :.
	cut := strings.LastIndexAny(name, ".:")
	if cut <= 0 {
		return APIItem{}, false
	}
	owner, member := name[:cut], name[cut+1:]
	for _, library := range ref.Libraries {
		if library.Name == owner {
			if entry, ok := findEntry(library.Functions, member); ok {
				sep := ":"
				if entry.Signature == "" {
					sep = "."
				}
				return itemFromEntry(APIKindFunction, owner+sep+entry.Name, entry), true
			}
		}
	}
	for _, typ := range ref.Types {
		if typ.Name == owner {
			if entry, ok := findEntry(typ.Methods, member); ok {
				return itemFromEntry(APIKindMethod, owner+":"+entry.Name, entry), true
			}
		}
	}
	return APIItem{}, false
}

func findEntry(entries []Entry, name string) (Entry, bool) {
	for _, entry := range entries {
		if entry.Name == name {
			return entry, true
		}
	}
	return Entry{}, false
}

// subLibraries returns the libraries one level below name, including tables
// such as marasi.encoding that hold only libraries.
func (ref APIReference) subLibraries(name string) []string {
	var names []string
	seen := map[string]bool{}
	for _, library := range ref.Libraries {
		rest, ok := strings.CutPrefix(library.Name, name+".")
		if !ok {
			continue
		}
		child, _, _ := strings.Cut(rest, ".")
		if !seen[child] {
			seen[child] = true
			names = append(names, name+"."+child)
		}
	}
	return names
}
