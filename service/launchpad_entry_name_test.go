package service

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestLaunchpadEntryName(t *testing.T) {
	t.Run("should give each entry its name", func(t *testing.T) {
		p := setupLaunchpadQueryProject(t)
		status, body := p.get("/launchpad/"+p.launchpads["two"].String(), "")
		if status != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		var launchpad struct {
			Name  string `json:"name"`
			Items []struct {
				ID   uuid.UUID `json:"id"`
				Name string    `json:"name"`
			} `json:"items"`
		}
		if err := json.Unmarshal([]byte(body), &launchpad); err != nil {
			t.Fatalf("decoding %s: %v", body, err)
		}
		names := map[uuid.UUID]string{}
		for _, item := range launchpad.Items {
			names[item.ID] = item.Name
		}
		if len(names) != 2 || names[p.ids["shared"]] != "/shared" || names[p.ids["other"]] != "/other" {
			t.Fatalf("\nwanted:\n/shared and /other\ngot:\n%s", body)
		}
	})
}
