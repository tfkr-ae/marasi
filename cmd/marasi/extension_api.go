package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

func init() {
	extensionCmd.AddCommand(extensionAPICmd)
}

var extensionAPICmd = &cobra.Command{
	Use:   "api [NAME]",
	Short: "Show the Lua API available to extensions",
	Long: `Show the Lua API available to extensions in this version of marasi.

Without NAME, list the hooks, actions, events, globals, libraries, types, and
standard Lua functions. NAME is "hooks", a hook, "actions" for the input and
result of extension actions, "events" for the reserved event names, an event
such as notify, a library such as marasi.crypto.aes or marasi.regex, a function
such as marasi.strings:upper, a type such as req or traffic, or a method such as
traffic:set_metadata. A function or method name may use . or :.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ref := extensions.Reference()
		stdout := cmd.OutOrStdout()
		if len(args) == 0 {
			if jsonOutput {
				return json.NewEncoder(stdout).Encode(ref)
			}
			return writeAPIOverview(stdout, ref)
		}
		item, ok := findAPIItem(ref, args[0])
		if !ok {
			return fmt.Errorf("no Lua API entry named %q; run marasi extension api to list names", args[0])
		}
		if jsonOutput {
			return json.NewEncoder(stdout).Encode(item)
		}
		return writeAPIItem(stdout, item)
	},
}

// Kinds of apiItem. They are the kind values in --json output.
const (
	apiKindHooks    = "hooks"
	apiKindHook     = "hook"
	apiKindActions  = "actions"
	apiKindEvents   = "events"
	apiKindEvent    = "event"
	apiKindGlobal   = "global"
	apiKindLibrary  = "library"
	apiKindFunction = "function"
	apiKindType     = "type"
	apiKindMethod   = "method"
)

// apiItem is one named part of the reference.
type apiItem struct {
	Kind        string                       `json:"kind"`
	Name        string                       `json:"name"`
	Signature   string                       `json:"signature,omitempty"`
	Summary     string                       `json:"summary,omitempty"`
	VM          extensions.VMScope           `json:"vm,omitempty"`
	Permission  domain.ExtensionPermission   `json:"permission,omitempty"`
	Permissions []domain.ExtensionPermission `json:"permissions,omitempty"`
	Effect      extensions.Effect            `json:"effect,omitempty"`
	Entries     []extensions.Entry           `json:"entries,omitempty"`
	// Libraries names the sub-libraries of a library.
	Libraries []string `json:"libraries,omitempty"`
}

func apiItemFromEntry(kind, name string, entry extensions.Entry) apiItem {
	return apiItem{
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

func findAPIItem(ref extensions.APIReference, name string) (apiItem, bool) {
	if name == "hooks" {
		return apiItem{Kind: apiKindHooks, Name: name, Entries: ref.Hooks}, true
	}
	for _, hook := range ref.Hooks {
		if hook.Name == name {
			return apiItemFromEntry(apiKindHook, hook.Name, hook), true
		}
	}
	if name == "actions" {
		return apiItem{Kind: apiKindActions, Name: name, Entries: ref.Actions}, true
	}
	if name == "events" {
		return apiItem{Kind: apiKindEvents, Name: name, Entries: ref.Events}, true
	}
	if event, ok := findEntry(ref.Events, name); ok {
		return apiItemFromEntry(apiKindEvent, event.Name, event), true
	}
	for _, global := range ref.Globals {
		if global.Name == name {
			return apiItemFromEntry(apiKindGlobal, global.Name, global), true
		}
	}
	for _, library := range ref.Libraries {
		if library.Name == name {
			return apiItem{Kind: apiKindLibrary, Name: library.Name, Entries: library.Functions, Libraries: subLibraries(ref, library.Name)}, true
		}
	}
	if libraries := subLibraries(ref, name); len(libraries) > 0 {
		return apiItem{Kind: apiKindLibrary, Name: name, Libraries: libraries}, true
	}
	for _, typ := range ref.Types {
		if typ.Name == name {
			return apiItem{Kind: apiKindType, Name: typ.Name, Summary: typ.Summary, Entries: typ.Methods}, true
		}
	}
	// A function or method name splits at its last . or :.
	cut := strings.LastIndexAny(name, ".:")
	if cut <= 0 {
		return apiItem{}, false
	}
	owner, member := name[:cut], name[cut+1:]
	for _, library := range ref.Libraries {
		if library.Name == owner {
			if entry, ok := findEntry(library.Functions, member); ok {
				sep := ":"
				if entry.Signature == "" {
					sep = "."
				}
				return apiItemFromEntry(apiKindFunction, owner+sep+entry.Name, entry), true
			}
		}
	}
	for _, typ := range ref.Types {
		if typ.Name == owner {
			if entry, ok := findEntry(typ.Methods, member); ok {
				return apiItemFromEntry(apiKindMethod, owner+":"+entry.Name, entry), true
			}
		}
	}
	return apiItem{}, false
}

func findEntry(entries []extensions.Entry, name string) (extensions.Entry, bool) {
	for _, entry := range entries {
		if entry.Name == name {
			return entry, true
		}
	}
	return extensions.Entry{}, false
}

// subLibraries returns the libraries one level below name, including tables
// such as marasi.encoding that hold only libraries.
func subLibraries(ref extensions.APIReference, name string) []string {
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

func writeAPIOverview(w io.Writer, ref extensions.APIReference) error {
	var b strings.Builder
	b.WriteString(`Call library functions and object methods with a colon: marasi.strings:upper(s), request:method().
There is no string library, so use marasi.strings and marasi.regex. A Lua error
in a hook is logged and the request, response, or message continues. A timed-out
or interrupted hook fails open under hooks:read and drops the item under hooks:write.

HOOKS
`)
	for _, hook := range ref.Hooks {
		fmt.Fprintf(&b, "  %s%s\n", hook.Name, hook.Signature)
	}
	b.WriteString("\nACTIONS\n")
	for _, shape := range ref.Actions {
		fmt.Fprintf(&b, "  %s: %s\n", shape.Name, shape.Signature)
	}
	b.WriteString("\nEVENTS\n")
	for _, event := range ref.Events {
		fmt.Fprintf(&b, "  %s%s\n", event.Name, event.Signature)
	}
	b.WriteString("\nGLOBALS\n")
	for _, global := range ref.Globals {
		fmt.Fprintf(&b, "  %s%s\n", global.Name, global.Signature)
	}
	b.WriteString("\nLIBRARIES\n")
	if err := writeAPINameTable(&b, ref.Libraries); err != nil {
		return err
	}
	b.WriteString("\nTYPES\n")
	for _, typ := range ref.Types {
		fmt.Fprintf(&b, "  %s\n", typ.Name)
	}
	b.WriteString("\nSTANDARD LUA\n")
	if err := writeAPINameTable(&b, ref.Standard); err != nil {
		return err
	}
	b.WriteString("\nRun marasi extension api NAME for one hook, event, library, function, type, or method.\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// writeAPINameTable writes each library's name and its function names, aligned.
func writeAPINameTable(w io.Writer, libraries []extensions.Library) error {
	table := newTableWriter(w)
	for _, library := range libraries {
		fmt.Fprintf(table, "  %s\t%s\n", library.Name, entryNames(library.Functions))
	}
	return table.Flush()
}

func writeAPIItem(w io.Writer, item apiItem) error {
	var b strings.Builder
	switch item.Kind {
	case apiKindHooks, apiKindEvents:
		for _, entry := range item.Entries {
			writeAPIEntry(&b, entry.Name, entry)
		}
	case apiKindActions:
		for _, shape := range item.Entries {
			writeAPIEntry(&b, shape.Name+": ", shape)
		}
	case apiKindLibrary:
		for _, function := range item.Entries {
			sep := ":"
			if function.Signature == "" {
				sep = "."
			}
			writeAPIEntry(&b, item.Name+sep+function.Name, function)
		}
		if len(item.Libraries) > 0 {
			b.WriteString("Libraries:\n")
			for _, library := range item.Libraries {
				fmt.Fprintf(&b, "  %s\n", library)
			}
		}
	case apiKindType:
		fmt.Fprintf(&b, "%s\n    %s\n\n", item.Name, item.Summary)
		for _, method := range item.Entries {
			writeAPIEntry(&b, item.Name+":"+method.Name, method)
		}
	default:
		writeAPIEntry(&b, item.Name, extensions.Entry{
			Signature:   item.Signature,
			Summary:     item.Summary,
			VM:          item.VM,
			Permission:  item.Permission,
			Permissions: item.Permissions,
			Effect:      item.Effect,
		})
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func writeAPIEntry(b *strings.Builder, name string, entry extensions.Entry) {
	fmt.Fprintf(b, "%s%s\n    %s\n", name, entry.Signature, entry.Summary)
	var meta []string
	if entry.VM != "" {
		meta = append(meta, "vm: "+string(entry.VM))
	}
	if len(entry.Permissions) > 0 {
		perms := make([]string, len(entry.Permissions))
		for i, perm := range entry.Permissions {
			perms[i] = string(perm)
		}
		meta = append(meta, "permissions: "+strings.Join(perms, ", "))
	} else if entry.Permission != "" {
		meta = append(meta, "permission: "+string(entry.Permission))
	}
	if entry.Effect != "" {
		meta = append(meta, "effect: "+string(entry.Effect))
	}
	if len(meta) > 0 {
		fmt.Fprintf(b, "    %s\n", strings.Join(meta, " | "))
	}
}

func entryNames(entries []extensions.Entry) string {
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name
	}
	return strings.Join(names, " ")
}
