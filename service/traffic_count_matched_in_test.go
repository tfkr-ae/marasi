package service

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

// countServer serves the control API over repo.
func countServer(repo *countingTrafficRepository) *Server {
	return newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
}

// countGet serves one GET of target.
func countGet(server *Server, target string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
	return response
}

func TestTrafficCountMatchedIn(t *testing.T) {
	t.Parallel()

	t.Run("should read each matched_in parameter as one comma-joined group and return the groups in order", func(t *testing.T) {
		repo := &countingTrafficRepository{result: domain.TrafficCount{
			Count: 7, Complete: map[domain.JobName]bool{domain.JobTrafficIndex: true},
			MatchedIn: []domain.TrafficMatchedInCount{
				{Sources: []string{"request_body", "request_head"}, Count: 5},
				{Sources: []string{"finding"}, Count: 100_000, Capped: true},
			},
		}}
		server := countServer(repo)
		response := countGet(server, "/traffic/count?q=zephyr&matched_in="+url.QueryEscape("request_head,request_body")+"&matched_in=finding")

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", response.Code, response.Body)
		}
		want := [][]string{{"request_head", "request_body"}, {"finding"}}
		if repo.query == nil || !reflect.DeepEqual(repo.query.MatchedIn, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%+v", want, repo.query)
		}
		body := `{"count":7,"capped":false,"index":{"complete":true},"matched_in":[` +
			`{"sources":["request_body","request_head"],"count":5,"capped":false},` +
			`{"sources":["finding"],"count":100000,"capped":true}]}` + "\n"
		if response.Body.String() != body {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", body, response.Body)
		}
	})

	t.Run("should send an empty matched_in value as an empty group", func(t *testing.T) {
		repo := &countingTrafficRepository{}
		countGet(countServer(repo), "/traffic/count?q=zephyr&matched_in=")
		if repo.query == nil || len(repo.query.MatchedIn) != 1 || repo.query.MatchedIn[0] != nil {
			t.Fatalf("\nwanted:\none empty group\ngot:\n%+v", repo.query)
		}
	})

	t.Run("should return 400 invalid_matched_in for a group the repository refuses", func(t *testing.T) {
		repo := &countingTrafficRepository{err: fmt.Errorf("%w: unknown source \"headers\"", domain.ErrInvalidMatchedIn)}
		response := countGet(countServer(repo), "/traffic/count?q=zephyr&matched_in=headers")
		want := "{\"error\":\"invalid_matched_in\",\"message\":\"invalid matched_in: unknown source \\\"headers\\\"\"}\n"
		if response.Code != http.StatusBadRequest || response.Body.String() != want {
			t.Fatalf("\nwanted:\n400 %s\ngot:\n%d %s", want, response.Code, response.Body)
		}
		if !errors.Is(repo.err, domain.ErrInvalidMatchedIn) {
			t.Fatal("the stub error lost its sentinel")
		}
	})
}
