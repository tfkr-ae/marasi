package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestReportingCreateLinksRequests(t *testing.T) {
	t.Parallel()

	for _, resource := range []string{"finding", "test-case"} {
		send := func(server *Server, method, path, body string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			server.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
			return w
		}
		seed := func(t *testing.T, repo *reportingReadBarrier) uuid.UUID {
			t.Helper()
			id := uuid.New()
			if err := repo.InsertRequest(&domain.ProxyRequest{ID: id, Method: "GET", Scheme: "http", Host: "example.test", Path: "/proof", RequestedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			return id
		}

		t.Run(resource+"/should link every sent request once and publish a link event for each", func(t *testing.T) {
			t.Parallel()
			server, repo, _ := newReportingSQLiteControl(t, resource)
			first, second := seed(t, repo), seed(t, repo)
			subscriber := server.events.subscribe()
			defer server.events.unsubscribe(subscriber)

			w := send(server, "POST", "/"+resource, fmt.Sprintf(`{"title":"with evidence","requests":[%q,%q,%q]}`, first, second, first))
			if w.Code != http.StatusOK {
				t.Fatalf("\nwanted:\n200\ngot:\n%d %s", w.Code, w.Body)
			}
			var created struct {
				ID uuid.UUID `json:"id"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			detail := send(server, "GET", "/"+resource+"/"+created.ID.String(), "").Body.String()
			if strings.Count(detail, `"host":"example.test"`) != 2 || !strings.Contains(detail, first.String()) || !strings.Contains(detail, second.String()) {
				t.Fatalf("\nwanted:\nboth requests linked once\ngot:\n%s", detail)
			}
			var names []string
			for range 3 {
				names = append(names, (<-subscriber.events).name)
			}
			want := []string{resource + ".created", resource + ".linked", resource + ".linked"}
			if fmt.Sprint(names) != fmt.Sprint(want) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, names)
			}
		})

		t.Run(resource+"/should refuse an unknown request and create nothing", func(t *testing.T) {
			t.Parallel()
			server, repo, _ := newReportingSQLiteControl(t, resource)
			known := seed(t, repo)
			missing := uuid.New()
			w := send(server, "POST", "/"+resource, fmt.Sprintf(`{"title":"missing evidence","requests":[%q,%q]}`, known, missing))
			if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), `"not_found"`) || !strings.Contains(w.Body.String(), "pair "+missing.String()+" is not in the open project") {
				t.Fatalf("\nwanted:\n404 not_found naming pair %s\ngot:\n%d %s", missing, w.Code, w.Body)
			}
			if list := send(server, "GET", "/"+resource, "").Body.String(); strings.Contains(list, "missing evidence") {
				t.Fatalf("\nwanted:\nno record created\ngot:\n%s", list)
			}
		})

		t.Run(resource+"/should refuse a malformed request id", func(t *testing.T) {
			t.Parallel()
			server, _, _ := newReportingSQLiteControl(t, resource)
			for _, body := range []string{`{"title":"t","requests":["nope"]}`, `{"title":"t","requests":"x"}`, `{"title":"t","requests":null}`} {
				if w := send(server, "POST", "/"+resource, body); w.Code != http.StatusBadRequest {
					t.Fatalf("\nwanted:\n400 for %s\ngot:\n%d %s", body, w.Code, w.Body)
				}
			}
		})

		t.Run(resource+"/should refuse requests on update", func(t *testing.T) {
			t.Parallel()
			server, repo, path := newReportingSQLiteControl(t, resource)
			id := seed(t, repo)
			if w := send(server, "POST", path, fmt.Sprintf(`{"requests":[%q]}`, id)); w.Code != http.StatusBadRequest {
				t.Fatalf("\nwanted:\n400\ngot:\n%d %s", w.Code, w.Body)
			}
		})
	}
}
