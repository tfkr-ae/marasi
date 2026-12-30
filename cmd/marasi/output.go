package main

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

// writeJSONBody prints a route's JSON response body as it is, for --json
// (docs/adr/2026-10-06-json-flag-for-agents.md).
func writeJSONBody(cmd *cobra.Command, body []byte) error {
	_, err := cmd.OutOrStdout().Write(body)
	return err
}

// writeConfirmation ends a command that changes something: the JSON body for
// --json, else one line on stderr (docs/adr/2026-10-06-cli-output-contract.md).
func writeConfirmation(cmd *cobra.Command, body []byte, format string, args ...any) error {
	if jsonOutput {
		return writeJSONBody(cmd, body)
	}
	_, err := fmt.Fprintf(cmd.ErrOrStderr(), format, args...)
	return err
}

// appendJSONFields adds fields, written as "name":value pairs, to the end of
// the JSON object body, so the object's own fields keep their order.
func appendJSONFields(body []byte, fields string) []byte {
	object := bytes.TrimSuffix(bytes.TrimSpace(body), []byte("}"))
	return fmt.Appendf(nil, "%s,%s}\n", object, fields)
}

// newTableWriter returns the tab writer human output uses for aligned
// columns: two spaces between columns. Flush it after the last row.
func newTableWriter(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
}

// listTable writes a list command's human rows as aligned columns, with the
// column names both above and below the rows so a long list keeps its labels
// in view. An empty list prints nothing (docs/adr/2026-10-17-list-tables-name-their-columns-above-and-below.md).
type listTable struct {
	writer  *tabwriter.Writer
	columns string
	started bool
	err     error // the first write error; tabwriter does not keep it for Flush
}

// newListTable starts a table with the given column names. Call flush after
// the last row.
func newListTable(w io.Writer, columns ...string) *listTable {
	return &listTable{writer: newTableWriter(w), columns: strings.Join(columns, "\t") + "\n"}
}

func (t *listTable) write(text string) {
	if t.err == nil {
		_, t.err = io.WriteString(t.writer, text)
	}
}

// row adds one row, printing each cell as fmt.Print would.
func (t *listTable) row(cells ...any) {
	if !t.started {
		t.write(t.columns)
		t.started = true
	}
	for index, cell := range cells {
		if index > 0 {
			t.write("\t")
		}
		t.write(fmt.Sprint(cell))
	}
	t.write("\n")
}

// flush writes the footer and the aligned table.
func (t *listTable) flush() error {
	if t.started {
		t.write(t.columns)
	}
	if t.err != nil {
		return t.err
	}
	return t.writer.Flush()
}
