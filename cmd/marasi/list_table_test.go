package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"testing"
)

func TestListTableNamesItsColumns(t *testing.T) {
	t.Run("an empty list prints no header or footer", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, `{"items":[]}`)

		stdout, stderr, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "finding", "list")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if stdout != "" || stderr != "" {
			t.Fatalf("\nwanted:\nempty stdout and stderr\ngot:\nstdout %q stderr %q", stdout, stderr)
		}
	})
}

// failingWriter fails its failAt'th write and accepts every other one.
type failingWriter struct{ writes, failAt int }

var errWriting = errors.New("write failed")

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.writes++; w.writes == w.failAt {
		return 0, errWriting
	}
	return len(p), nil
}

func TestHumanOutputReturnsWriteErrors(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		failAt int
		write  func(io.Writer) error
	}{
		{"a table row the tab writer flushes early", 1, func(w io.Writer) error {
			table := newListTable(w, "NAME")
			table.row("one")
			return table.flush()
		}},
		{"an Armory template", 1, func(w io.Writer) error {
			return writeArmoryTemplateListHuman([]byte(`{"items":[{"id":"a"}]}`), w)
		}},
		{"an Armory template's framing", 2, func(w io.Writer) error {
			return writeArmoryTemplateListHuman([]byte(`{"items":[{"id":"a","framing":"grpc"}]}`), w)
		}},
		{"the line between Armory templates", 2, func(w io.Writer) error {
			return writeArmoryTemplateListHuman([]byte(`{"items":[{},{}]}`), w)
		}},
		{"the line between Armory runs", 2, func(w io.Writer) error {
			return writeArmoryRunListHuman([]byte(`{"items":[{},{}]}`), w)
		}},
		{"the line between failed attempts", 2, func(w io.Writer) error {
			return writeArmoryFailedAttemptsHuman([]byte(`{"items":[{},{}]}`), w)
		}},
		{"the notes cursor", 1, func(w io.Writer) error {
			return writeNotesListHuman([]byte(`{"items":[],"next_cursor":"a"}`), &bytes.Buffer{}, w)
		}},
		{"a sitemap level's header", 1, func(w io.Writer) error {
			return writeSitemapLevelsHuman([]byte(`{"levels":[{"node":"a","missing":true}],"sitemap":{"complete":true}}`), w, &bytes.Buffer{})
		}},
	} {
		t.Run("should return the error for "+test.name, func(t *testing.T) {
			if err := test.write(&failingWriter{failAt: test.failAt}); !errors.Is(err, errWriting) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", errWriting, err)
			}
		})
	}
}
