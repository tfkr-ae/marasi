package service

import (
	"net/http"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

// bulkNoteBody is the body of POST /traffic/bulk/note: a selection and
// either a non-empty append text or clear set to true.
type bulkNoteBody struct {
	bulkSelection
	Append *string `json:"append"`
	Clear  bool    `json:"clear"`
}

// apply appends to or clears the notes of sel, or returns
// errInvalidBulkRequest when the body does not name exactly one of them. An
// empty append text returns domain.ErrEmptyNote from the repository.
func (b *bulkNoteBody) apply(repo domain.TrafficRepository, sel domain.Selection) (int, error) {
	switch {
	case b.Append != nil && !b.Clear:
		return repo.AppendNote(sel, *b.Append)
	case b.Append == nil && b.Clear:
		return repo.ClearNotes(sel)
	default:
		return 0, errInvalidBulkRequest
	}
}

// bulkNoteInput is the body of POST /traffic/bulk/note.
type bulkNoteInput struct {
	bulkSelectionInput
	Append *string `json:"append,omitempty" jsonschema:"text to add, not empty; give either append or clear"`
	Clear  bool    `json:"clear,omitempty" jsonschema:"true deletes the notes; give either append or clear"`
	requiredProjectToken
}

var _ = declareTool(routeTool[bulkNoteInput, bulkResult](toolSpec{
	name:   "traffic_bulk_note",
	route:  "POST /traffic/bulk/note",
	effect: toolDestroys,
	description: `Add text to the notes of captured pairs, one or many, or delete their notes. ` +
		`append keeps a note that exists and adds the text after a blank line; a pair with no note gets the text as its note. ` +
		`clear deletes the notes for good. To replace one pair's note, use notes_set.` + bulkSelectionNote,
}))

func addTrafficBulkNoteRoute(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("POST /traffic/bulk/note", func(w http.ResponseWriter, r *http.Request) {
		var body bulkNoteBody
		serveBulk(w, r, proxy, events, changeNote, &body, body.apply)
	})
}
