package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

// pathCountingTrafficRepository records the query CountTrafficByPath
// receives and answers with result, or err when set.
type pathCountingTrafficRepository struct {
	domain.TrafficRepository
	query  *domain.TrafficPathCountQuery
	result domain.TrafficPathCounts
	err    error
}

func (s *pathCountingTrafficRepository) CountTrafficByPathContext(_ context.Context, q domain.TrafficPathCountQuery) (domain.TrafficPathCounts, error) {
	s.query = &q
	return s.result, s.err
}

func TestTrafficCountByPath(t *testing.T) {
	t.Parallel()

	serve := func(repo *pathCountingTrafficRepository, target string) *httptest.ResponseRecorder {
		server := newTestServer(&marasi.Proxy{TrafficRepo: repo}, func() {})
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
		return response
	}
	asOf := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")

	t.Run("should pass q, exclude and as_of to the repository and return every origin and path with the as_of used", func(t *testing.T) {
		repo := &pathCountingTrafficRepository{result: domain.TrafficPathCounts{
			Counts: []*domain.TrafficPathCount{
				{Origin: "https://api.example", Path: "/chat.v1.Chat/Send", Count: 3},
				{Origin: "http://api.example:8080", Path: "/chat.v1.Chat/List", Count: 1},
			},
			AsOf:     &asOf,
			Complete: map[domain.JobName]bool{domain.JobTrafficIndex: true},
		}}
		text := `request_framing = "grpc" OR request_framing = "grpc-web" OR request_framing = "connect"`

		response := serve(repo, "/traffic/count/by-path?q="+url.QueryEscape(text)+"&exclude=image/*&as_of="+asOf.String())

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d %s", http.StatusOK, response.Code, response.Body)
		}
		want := domain.TrafficPathCountQuery{Text: text, Exclusion: []string{"image/*"}, AsOf: &asOf}
		if repo.query == nil || !reflect.DeepEqual(*repo.query, want) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, repo.query)
		}
		wantBody := `{"items":[{"origin":"https://api.example","path":"/chat.v1.Chat/Send","count":3},` +
			`{"origin":"http://api.example:8080","path":"/chat.v1.Chat/List","count":1}],"as_of":"` + asOf.String() + `","index":{"complete":true}}` + "\n"
		if body := response.Body.String(); body != wantBody {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantBody, body)
		}
	})

	t.Run("should return no items and a null as_of with no pairs, and report the sitemap job for a sitemap condition", func(t *testing.T) {
		repo := &pathCountingTrafficRepository{result: domain.TrafficPathCounts{Counts: []*domain.TrafficPathCount{}}}
		response := serve(repo, "/traffic/count/by-path")
		want := `{"items":[],"as_of":null,"index":{"complete":false}}` + "\n"
		if response.Code != http.StatusOK || response.Body.String() != want || repo.query == nil || repo.query.AsOf != nil {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body)
		}

		repo = &pathCountingTrafficRepository{result: domain.TrafficPathCounts{
			Counts: []*domain.TrafficPathCount{}, AsOf: &asOf,
			Complete: map[domain.JobName]bool{domain.JobSitemap: false},
		}}
		response = serve(repo, "/traffic/count/by-path?q="+url.QueryEscape(`sitemap = "https://a.test"`))
		want = `{"items":[],"as_of":"` + asOf.String() + `","index":{"complete":false},"sitemap":{"complete":false}}` + "\n"
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("\nwanted:\n200 %s\ngot:\n%d %s", want, response.Code, response.Body)
		}
	})

	t.Run("should return 400 invalid_query with the message and position of a query error", func(t *testing.T) {
		repo := &pathCountingTrafficRepository{err: &domain.QueryError{Message: `unknown field "stauts"`, Position: 1}}

		response := serve(repo, "/traffic/count/by-path?q=stauts")

		want := "{\"error\":\"invalid_query\",\"message\":\"unknown field \\\"stauts\\\"\",\"position\":1}\n"
		if response.Code != http.StatusBadRequest || response.Body.String() != want {
			t.Fatalf("\nwanted:\n400 %s\ngot:\n%d %s", want, response.Code, response.Body)
		}
	})

	t.Run("should return 400 bad_request for a malformed as_of", func(t *testing.T) {
		repo := &pathCountingTrafficRepository{}
		response := serve(repo, "/traffic/count/by-path?as_of=nope")
		if response.Code != http.StatusBadRequest || repo.query != nil {
			t.Fatalf("\nwanted:\n400 without a count\ngot:\n%d %s", response.Code, response.Body)
		}
	})
}
