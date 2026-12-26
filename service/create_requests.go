package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
)

// decodeCreateRequests reads the "requests" field of a test case or finding
// create body: the ids of the pairs to link as evidence when the record is
// created. A repeated id is linked once. It returns an empty, non-nil slice
// for an empty list, so a caller can tell the field was sent.
func decodeCreateRequests(raw json.RawMessage) ([]uuid.UUID, error) {
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, errors.New("invalid requests")
	}
	ids := make([]uuid.UUID, 0, len(values))
	for _, value := range values {
		id, err := uuid.Parse(value)
		if err != nil {
			return nil, errors.New("invalid request id")
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// writeMissingCreateRequest refuses a test case or finding create that names a
// pair the open project does not hold, naming that pair, and reports whether
// it refused. A pair it cannot read is refused as a storage failure. It checks
// every pair before the create writes anything, so the create links all of them
// or none.
func writeMissingCreateRequest(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, ids []uuid.UUID) bool {
	if len(ids) == 0 {
		return false
	}
	trafficRepo, err := proxy.GetTrafficRepo()
	if err != nil {
		writeRefusal(w, r, http.StatusNotFound, "not_found", "no project is open")
		return true
	}
	for _, id := range ids {
		if _, err := trafficRepo.GetRequestResponseRow(id); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				writeRefusal(w, r, http.StatusInternalServerError, "internal_server_error", fmt.Sprintf("reading pair %s failed; nothing was created", id))
				return true
			}
			writeRefusal(w, r, http.StatusNotFound, "not_found", fmt.Sprintf("pair %s is not in the open project; nothing was created", id))
			return true
		}
	}
	return false
}
