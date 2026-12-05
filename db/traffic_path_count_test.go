package db

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/tfkr-ae/marasi/domain"
)

// pathCounts flattens counts to origin, path and count in the order returned.
func pathCounts(counts domain.TrafficPathCounts) []domain.TrafficPathCount {
	var flat []domain.TrafficPathCount
	for _, c := range counts.Counts {
		flat = append(flat, *c)
	}
	return flat
}

// insertSchemedTraffic writes a request with the scheme, host and path.
func insertSchemedTraffic(t *testing.T, repo *Repository, scheme, host, path string) uuid.UUID {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	err := repo.InsertRequest(&domain.ProxyRequest{
		ID: id, Scheme: scheme, Method: "POST", Host: host, Path: path,
		Raw:         []byte("POST / HTTP/1.1\r\n\r\n"),
		Metadata:    map[string]any{},
		RequestedAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("inserting request: %v", err)
	}
	return id
}

// markFraming records the pair's request framing.
func markFraming(t *testing.T, repo *Repository, id uuid.UUID, name string) {
	t.Helper()
	if err := repo.RecordStreamedPair(&domain.StreamedPairRecord{PairID: id, State: domain.StreamedState{Request: framing(name)}}); err != nil {
		t.Fatalf("recording framing: %v", err)
	}
}

func TestTrafficRepo_CountTrafficByPath(t *testing.T) {
	t.Parallel()
	t.Run("should count the matching pairs by origin and by path without its query", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		for _, pair := range []struct{ scheme, host, path, framing string }{
			{"https", "api.example", "/chat.v1.Chat/Send", "grpc"},
			{"https", "api.example", "/chat.v1.Chat/Send?trace=1", "grpc"},
			{"https", "api.example", "/chat.v1.Chat/Send?trace=2", "grpc-web"},
			{"https", "api.example", "/chat.v1.Chat/List", "connect"},
			{"http", "api.example", "/chat.v1.Chat/List", "grpc"},
			{"https", "api.example:8443", "/chat.v1.Chat/List", "grpc"},
			{"https", "api.example", "/chat.v1.Chat/List", "sse"},
			{"https", "api.example", "/index.html", ""},
		} {
			id := insertSchemedTraffic(t, repo, pair.scheme, pair.host, pair.path)
			if pair.framing != "" {
				markFraming(t, repo, id, pair.framing)
			}
		}

		got, err := repo.CountTrafficByPath(domain.TrafficPathCountQuery{Text: `request_framing = "grpc" OR request_framing = "grpc-web" OR request_framing = "connect"`})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		want := []domain.TrafficPathCount{
			{Origin: "https://api.example", Path: "/chat.v1.Chat/Send", Count: 3},
			{Origin: "http://api.example", Path: "/chat.v1.Chat/List", Count: 1},
			{Origin: "https://api.example", Path: "/chat.v1.Chat/List", Count: 1},
			{Origin: "https://api.example:8443", Path: "/chat.v1.Chat/List", Count: 1},
		}
		if !slices.Equal(pathCounts(got), want) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, pathCounts(got))
		}
	})

	t.Run("should count a path that is only a query, or empty, under its own path", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		insertSchemedTraffic(t, repo, "https", "api.example", "?only=query")
		insertSchemedTraffic(t, repo, "https", "api.example", "")
		insertSchemedTraffic(t, repo, "https", "", "/no-host")

		got, err := repo.CountTrafficByPath(domain.TrafficPathCountQuery{})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		want := []domain.TrafficPathCount{
			{Origin: "https://api.example", Path: "", Count: 2},
			{Origin: "https://", Path: "/no-host", Count: 1},
		}
		if !slices.Equal(pathCounts(got), want) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, pathCounts(got))
		}
	})

	t.Run("should count only pairs at or below as_of that survive the exclusion, and return the bound", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		insertTraffic(t, repo, "GET", "api.example", "/a")
		insertTypedPair(t, repo, "image/png")
		asOf := insertTraffic(t, repo, "GET", "api.example", "/a?x=1")
		newest := insertTraffic(t, repo, "GET", "api.example", "/a")

		got, err := repo.CountTrafficByPath(domain.TrafficPathCountQuery{Exclusion: []string{"image/*"}, AsOf: &asOf})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		want := []domain.TrafficPathCount{{Origin: "https://api.example", Path: "/a", Count: 2}}
		if !slices.Equal(pathCounts(got), want) || got.AsOf == nil || *got.AsOf != asOf {
			t.Fatalf("\nwanted:\n%+v as of %s\ngot:\n%+v as of %v", want, asOf, pathCounts(got), got.AsOf)
		}

		got, err = repo.CountTrafficByPath(domain.TrafficPathCountQuery{Text: `path = "/a*"`})
		if err != nil || got.AsOf == nil || *got.AsOf != newest {
			t.Fatalf("\nwanted:\nas of %s\ngot:\n%v, %v", newest, got.AsOf, err)
		}
		if want := []domain.TrafficPathCount{{Origin: "https://api.example", Path: "/a", Count: 3}}; !slices.Equal(pathCounts(got), want) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, pathCounts(got))
		}
	})

	t.Run("should return no as_of and no counts, not nil, when the project has no pairs", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		got, err := repo.CountTrafficByPath(domain.TrafficPathCountQuery{})
		if err != nil || got.AsOf != nil || got.Counts == nil || len(got.Counts) != 0 {
			t.Fatalf("\nwanted:\nno as_of and no counts\ngot:\n%v, %+v, %v", got.AsOf, got.Counts, err)
		}
	})

	t.Run("should refuse an invalid query as the traffic list does", func(t *testing.T) {
		repo, teardown := setupTestDB(t)
		defer teardown()

		for _, text := range []string{`status_code = "ok"`, `nosuchfield = 1`, `request_framing =`} {
			_, err := repo.CountTrafficByPath(domain.TrafficPathCountQuery{Text: text})
			var queryErr *domain.QueryError
			if !errors.As(err, &queryErr) {
				t.Fatalf("query %q:\nwanted:\na *domain.QueryError\ngot:\n%v", text, err)
			}
			if want := ValidateTrafficQuery(text, nil, ""); want == nil || want.Error() != err.Error() {
				t.Fatalf("query %q:\nwanted:\nthe traffic list's error %v\ngot:\n%v", text, want, err)
			}
		}
	})
}
