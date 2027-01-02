package service

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// insertFrom captures one responded pair sent from source.
func (p *trafficListProject) insertFrom(t *testing.T, source domain.TrafficSource) uuid.UUID {
	t.Helper()
	return p.insertPair(t, domain.ProxyRequest{Raw: []byte("GET / HTTP/1.1\r\n\r\n"), Source: source}, domain.ProxyResponse{ContentType: "text/html", Length: "0"})
}

func TestTrafficSourceExclusionAPI(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (*trafficListProject, uuid.UUID) {
		p := setupTrafficListProject(t)
		p.insertFrom(t, domain.SourceCaptured)
		p.insertFrom(t, domain.SourceLaunchpad)
		p.insertFrom(t, domain.SourceRig)
		p.insertFrom(t, domain.SourceArmory)
		return p, p.insertFrom(t, domain.SourceArmory)
	}

	t.Run("should leave the source out of every read and report source.complete", func(t *testing.T) {
		p, asOf := setup(t)
		selection := `{"query":"","source_exclusion":["armory"],"as_of":"` + asOf.String() + `"}`
		for _, test := range []struct{ method, path, body, want string }{
			{http.MethodGet, "/traffic/count?exclude_source=armory", "", `{"count":3,"capped":false,"index":{"complete":true},"source":{"complete":true}}`},
			{http.MethodGet, "/traffic/count?exclude_source=rig", "", `{"count":4,"capped":false,"index":{"complete":true},"source":{"complete":true}}`},
			{http.MethodGet, "/traffic/count?exclude_source=armory&exclude_source=launchpad&exclude_source=rig", "", `{"count":1,"capped":false,"index":{"complete":true},"source":{"complete":true}}`},
			{http.MethodGet, "/traffic/count", "", `{"count":5,"capped":false,"index":{"complete":true}}`},
			{http.MethodGet, "/traffic/count/by-field?field=status_code&exclude_source=armory", "", `{"items":[{"value":"200","count":3}],"as_of":"` + asOf.String() + `","index":{"complete":true},"source":{"complete":true}}`},
			{http.MethodGet, "/traffic/count/by-path?exclude_source=armory", "", `{"items":[{"origin":"https://example.com","path":"/","count":3}],"as_of":"` + asOf.String() + `","index":{"complete":true},"source":{"complete":true}}`},
			{http.MethodGet, "/traffic/content-types?exclude_source=armory", "", `{"items":[{"content_type":"text/html","count":3}],"sitemap":{"complete":true},"source":{"complete":true}}`},
			{http.MethodGet, "/traffic/sitemap?exclude_source=armory", "", `{"items":[{"name":"https://example.com","segment":"https://example.com","pairs":3,"errors":0,"has_children":false}],"next_cursor":null,"sitemap":{"complete":true},"source":{"complete":true}}`},
			{http.MethodGet, "/traffic/sitemap?q=&as_of=" + asOf.String() + "&exclude_source=armory", "", `{"items":[{"name":"https://example.com","segment":"https://example.com","pairs":3,"errors":0,"has_children":false}],"next_cursor":null,"sitemap":{"complete":true},"source":{"complete":true}}`},
			{http.MethodPost, "/traffic/sitemap/levels", `{"nodes":[""],"source_exclusion":["armory","launchpad","rig"],"selection":` + selection + `}`,
				`{"levels":[{"node":"","items":[{"name":"https://example.com","segment":"https://example.com","pairs":1,"errors":0,"has_children":false,"matching":3,"matching_errors":0,"in_scope":true}],"next_cursor":null,"missing":false}],"sitemap":{"complete":true},"source":{"complete":true}}`},
		} {
			response := requestControlAPI(p.server, test.method, test.path, test.body)
			if response.Code != http.StatusOK || !sameJSON(t, response.Body.Bytes(), []byte(test.want)) {
				t.Errorf("%s %s\nwanted:\n%s\ngot:\n%d %s", test.method, test.path, test.want, response.Code, response.Body)
			}
		}
		response, body := p.get(t, "/traffic?exclude_source=armory")
		if len(body.Items) != 3 || !strings.Contains(response.Body.String(), `"source":{"complete":true}`) {
			t.Fatalf("\nwanted:\n3 pairs and source.complete\ngot:\n%s", response.Body)
		}
		responseRig, bodyRig := p.get(t, "/traffic?exclude_source=rig")
		if len(bodyRig.Items) != 4 || !strings.Contains(responseRig.Body.String(), `"source":{"complete":true}`) {
			t.Fatalf("\nwanted:\n4 pairs and source.complete\ngot:\n%s", responseRig.Body)
		}
	})

	// A client detects support this way: a service without the option ignores
	// the parameter and answers 204.
	t.Run("should refuse an unknown source with 400, on validation without a project too", func(t *testing.T) {
		p, asOf := setup(t)
		want := `{"error":"invalid_query","message":"invalid source exclusion \"chrome\": want armory, launchpad or rig"}` + "\n"
		for _, path := range []string{"/traffic?", "/traffic/count?", "/traffic/count/by-field?field=length&", "/traffic/count/by-path?", "/traffic/content-types?", "/traffic/sitemap?", "/traffic/query?"} {
			response := requestControlAPI(p.server, http.MethodGet, path+"exclude_source=chrome", "")
			assertControlAPIResponse(t, response, http.StatusBadRequest, want)
		}
		closed := newTestServer(nil, func() {})
		assertControlAPIResponse(t, requestControlAPI(closed, http.MethodGet, "/traffic/query?exclude_source=chrome", ""), http.StatusBadRequest, want)
		for _, source := range []string{"armory", "launchpad", "rig"} {
			if response := requestControlAPI(closed, http.MethodGet, "/traffic/query?exclude_source="+source, ""); response.Code != http.StatusNoContent {
				t.Fatalf("exclude_source=%s\nwanted:\n204\ngot:\n%d %s", source, response.Code, response.Body)
			}
		}
		if response := requestControlAPI(closed, http.MethodGet, "/traffic/query?scope=stream_message&exclude_source=armory&q="+url.QueryEscape(`framing = "grpc"`), ""); response.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400 for another scope\ngot:\n%d %s", response.Code, response.Body)
		}
		bulk := `{"selection":{"query":"","source_exclusion":["chrome"],"as_of":"` + asOf.String() + `"}}`
		if response := requestControlAPI(p.server, http.MethodPost, "/traffic/bulk/delete", bulk); response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "invalid_selection") {
			t.Fatalf("\nwanted:\n400 invalid_selection\ngot:\n%d %s", response.Code, response.Body)
		}
	})

	t.Run("should keep the excluded source's pairs in a bulk delete", func(t *testing.T) {
		p, asOf := setup(t)
		body := `{"selection":{"query":"","source_exclusion":["armory","rig"],"as_of":"` + asOf.String() + `"}}`
		assertControlAPIResponse(t, requestControlAPI(p.server, http.MethodPost, "/traffic/bulk/delete", body), http.StatusOK, `{"count":2}`+"\n")
		if _, body := p.get(t, "/traffic"); len(body.Items) != 3 {
			t.Fatalf("\nwanted:\nthe 2 Armory pairs and 1 rig pair\ngot:\n%v", body.ids())
		}
	})
}
