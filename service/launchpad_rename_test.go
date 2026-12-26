package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// assertEntryName reads the pair's name from GET /launchpad/{id}.
func (p *bulkProject) assertEntryName(t *testing.T, launchpadID, requestID uuid.UUID, want string) {
	t.Helper()
	response := requestControlAPI(p.server, http.MethodGet, "/launchpad/"+launchpadID.String(), "")
	var detail struct {
		Items []struct {
			ID   uuid.UUID `json:"id"`
			Name string    `json:"name"`
		} `json:"items"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decoding launchpad %s: %v", response.Body, err)
	}
	for _, item := range detail.Items {
		if item.ID == requestID {
			if item.Name != want {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q", want, item.Name)
			}
			return
		}
	}
	t.Fatalf("entry %s is not in launchpad %s", requestID, launchpadID)
}

func TestLaunchpadEntryRenameAPI(t *testing.T) {
	t.Parallel()

	t.Run("should store the name as given and publish one launchpad.entry_renamed event", func(t *testing.T) {
		for _, name := range []string{"Login as admin", "  spaced  ", "تسجيل 🔑", ""} {
			p, pad, e := moveProject(t, 1)
			subscriber := p.server.events.subscribe()
			defer p.server.events.unsubscribe(subscriber)

			response := requestControlAPI(p.server, http.MethodPost, "/launchpad/"+pad.String()+"/link/"+e[0].String(), fmt.Sprintf(`{"name":%q}`, name))

			want := fmt.Sprintf(`{"launchpad_id":%q,"request_id":%q,"name":%q}`, pad, e[0], name)
			assertControlAPIResponse(t, response, http.StatusOK, want+"\n")
			events := drainEvents(subscriber)
			if len(events) != 1 || events[0].name != "launchpad.entry_renamed" || string(events[0].data) != want {
				t.Fatalf("\nwanted:\nlaunchpad.entry_renamed %s\ngot:\n%v", want, eventSummary(events))
			}
			p.assertEntryName(t, pad, e[0], name)
		}
	})

	t.Run("should refuse a rename, publish nothing, and change nothing", func(t *testing.T) {
		p, pad, e := moveProject(t, 1)
		outside := p.insertPair(t, "GET")
		path := "/launchpad/" + pad.String() + "/link/" + e[0].String()
		if response := requestControlAPI(p.server, http.MethodPost, path, `{"name":"Kept"}`); response.Code != http.StatusOK {
			t.Fatalf("naming the entry: %d %s", response.Code, response.Body)
		}
		subscriber := p.server.events.subscribe()
		defer p.server.events.unsubscribe(subscriber)

		const named = `{"name":"Named"}`
		for _, test := range []struct {
			name, path, body string
			status           int
			want             string
		}{
			{"a pair that is not an entry", "/launchpad/" + pad.String() + "/link/" + outside.String(), named, http.StatusNotFound, "not_found"},
			{"a missing launchpad", "/launchpad/" + uuid.NewString() + "/link/" + e[0].String(), named, http.StatusNotFound, "not_found"},
			{"a bad launchpad id", "/launchpad/junk/link/" + e[0].String(), named, http.StatusBadRequest, "bad_request"},
			{"a bad request id", "/launchpad/" + pad.String() + "/link/junk", named, http.StatusBadRequest, "bad_request"},
			{"no name", path, `{}`, http.StatusBadRequest, "invalid_launchpad_request"},
			{"a null name", path, `{"name":null}`, http.StatusBadRequest, "invalid_launchpad_request"},
			{"a name that is not a string", path, `{"name":1}`, http.StatusBadRequest, "invalid_launchpad_request"},
			{"an unknown field", path, `{"name":"Named","extra":1}`, http.StatusBadRequest, "invalid_launchpad_request"},
			{"no body", path, ``, http.StatusBadRequest, "invalid_launchpad_request"},
		} {
			response := requestControlAPI(p.server, http.MethodPost, test.path, test.body)
			if want := `{"error":"` + test.want + `"}` + "\n"; response.Code != test.status || response.Body.String() != want {
				t.Errorf("%s: got %d %s, want %d %s", test.name, response.Code, response.Body, test.status, want)
			}
		}
		if events := drainEvents(subscriber); len(events) != 0 {
			t.Fatalf("\nwanted:\nno events\ngot:\n%v", eventSummary(events))
		}
		p.assertEntryName(t, pad, e[0], "Kept")
	})
}
