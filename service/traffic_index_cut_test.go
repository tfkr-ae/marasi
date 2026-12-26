package service

import (
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// indexCutBody is the part of a pair read or list item these tests read.
type indexCutBody struct {
	ID       uuid.UUID       `json:"id"`
	IndexCut trafficIndexCut `json:"index_cut"`
}

// insertBodies captures one responded pair with the given bodies.
func (p *trafficListProject) insertBodies(t *testing.T, requestBody, responseBody string) uuid.UUID {
	t.Helper()
	return p.insertPair(t, domain.ProxyRequest{Method: "POST", Raw: []byte("POST / HTTP/1.1\r\n\r\n" + requestBody)},
		domain.ProxyResponse{ContentType: "text/plain", Raw: []byte("HTTP/1.1 200 OK\r\n\r\n" + responseBody)})
}

func TestTrafficIndexCut(t *testing.T) {
	t.Parallel()

	t.Run("should report which bodies the search index cut in the traffic list and a pair read", func(t *testing.T) {
		p := setupTrafficListProject(t)
		large := "marker " + strings.Repeat("abcdefghij", 30<<10)
		both := p.insertBodies(t, large, large)
		response := p.insertBodies(t, "marker", large)
		small := p.insertBodies(t, "marker", "marker")
		// A text query indexes every captured pair first.
		p.getJSON(t, "/traffic?q="+url.QueryEscape(`"marker"`), &struct{}{})

		want := map[uuid.UUID]trafficIndexCut{
			both:     {RequestBody: true, ResponseBody: true},
			response: {ResponseBody: true},
			small:    {},
		}
		var list struct {
			Items []indexCutBody `json:"items"`
		}
		p.getJSON(t, "/traffic", &list)
		if len(list.Items) != len(want) {
			t.Fatalf("traffic list\nwanted:\n%d items\ngot:\n%+v", len(want), list.Items)
		}
		for _, item := range list.Items {
			if item.IndexCut != want[item.ID] {
				t.Fatalf("traffic list %s\nwanted:\n%+v\ngot:\n%+v", item.ID, want[item.ID], item.IndexCut)
			}
		}
		for id, cut := range want {
			var pair indexCutBody
			p.getJSON(t, "/traffic/"+id.String(), &pair)
			if pair.IndexCut != cut {
				t.Fatalf("pair read %s\nwanted:\n%+v\ngot:\n%+v", id, cut, pair.IndexCut)
			}
		}
	})
}
