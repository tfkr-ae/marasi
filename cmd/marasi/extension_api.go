package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/extensions"
)

func init() {
	extensionCmd.AddCommand(extensionAPICmd)
}

var extensionAPICmd = &cobra.Command{
	Use:   "api [NAME]",
	Short: "Show the Lua API available to rigs",
	Long: `Show the Lua API available to rigs in this version of marasi.

Without NAME, list the hooks, actions, events, globals, libraries, types, and
standard Lua functions. NAME is "hooks", a hook, "actions" for the input and
result of rig actions, "events" for the reserved event names, an event
such as notify or badge, a library such as marasi.crypto.aes or marasi.regex, a function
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
		item, ok := ref.Find(args[0])
		if !ok {
			return fmt.Errorf("no Lua API entry named %q; run marasi rig api to list names", args[0])
		}
		if jsonOutput {
			return json.NewEncoder(stdout).Encode(item)
		}
		return writeAPIItem(stdout, item)
	},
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
	b.WriteString("\nRun marasi rig api NAME for one hook, event, library, function, type, or method.\n")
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

func writeAPIItem(w io.Writer, item extensions.APIItem) error {
	var b strings.Builder
	switch item.Kind {
	case extensions.APIKindHooks, extensions.APIKindEvents:
		for _, entry := range item.Entries {
			writeAPIEntry(&b, entry.Name, entry)
		}
	case extensions.APIKindActions:
		for _, shape := range item.Entries {
			writeAPIEntry(&b, shape.Name+": ", shape)
		}
	case extensions.APIKindLibrary:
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
	case extensions.APIKindType:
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
