package service

import (
	"cmp"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

// trafficListProject is a real project with responded pairs of chosen
// content types, oldest first in ids.
type trafficListProject struct {
	repo   *db.Repository
	server *Server
	ids    []uuid.UUID
}

func setupTrafficListProject(t *testing.T, contentTypes ...string) *trafficListProject {
	t.Helper()
	repo := newTestRepository(t)
	p := &trafficListProject{repo: repo, server: newTestServer(&marasi.Proxy{TrafficRepo: repo, LaunchpadRepo: repo}, func() {})}
	for _, contentType := range contentTypes {
		p.ids = append(p.ids, p.insert(t, contentType))
	}
	return p
}

// insert captures one responded pair with contentType.
func (p *trafficListProject) insert(t *testing.T, contentType string) uuid.UUID {
	t.Helper()
	return p.insertPair(t, domain.ProxyRequest{Raw: []byte("GET / HTTP/1.1\r\n\r\n")}, domain.ProxyResponse{ContentType: contentType, Length: "0"})
}

// insertPair captures request and response as one pair, a millisecond after
// the previous one so ids follow insertion order. It sets the id, times
// and scheme, and defaults a method, host, path, status or metadata left empty.
func (p *trafficListProject) insertPair(t *testing.T, request domain.ProxyRequest, response domain.ProxyResponse) uuid.UUID {
	t.Helper()
	time.Sleep(time.Millisecond)
	id := uuid.Must(uuid.NewV7())
	now := time.Now().UTC().Truncate(time.Millisecond)
	request.ID, request.RequestedAt, response.ID, response.RespondedAt = id, now, id, now
	request.Scheme = "https"
	request.Method = cmp.Or(request.Method, http.MethodGet)
	request.Host = cmp.Or(request.Host, "example.com")
	request.Path = cmp.Or(request.Path, "/")
	response.Status = cmp.Or(response.Status, "200 OK")
	response.StatusCode = cmp.Or(response.StatusCode, http.StatusOK)
	if request.Metadata == nil {
		request.Metadata = map[string]any{}
	}
	response.Metadata = map[string]any{}
	if response.Raw == nil {
		response.Raw = []byte{}
	}
	if err := p.repo.InsertRequest(&request); err != nil {
		t.Fatalf("inserting request: %v", err)
	}
	if err := p.repo.InsertResponse(&response); err != nil {
		t.Fatalf("inserting response: %v", err)
	}
	return id
}

// trafficPageBody is the part of a GET /traffic body these tests read.
type trafficPageBody struct {
	Items []struct {
		ID uuid.UUID `json:"id"`
	} `json:"items"`
	NextCursor *string    `json:"next_cursor"`
	PrevCursor *string    `json:"prev_cursor"`
	AsOf       *uuid.UUID `json:"as_of"`
}

func (b trafficPageBody) ids() []uuid.UUID {
	ids := make([]uuid.UUID, len(b.Items))
	for i, item := range b.Items {
		ids[i] = item.ID
	}
	return ids
}

func (p *trafficListProject) get(t *testing.T, path string) (*httptest.ResponseRecorder, trafficPageBody) {
	t.Helper()
	return requestJSON[trafficPageBody](t, p.server, http.MethodGet, path, "")
}

func TestTrafficListQuery(t *testing.T) {
	t.Parallel()

	t.Run("should hide excluded content types and keep pairs with none", func(t *testing.T) {
		p := setupTrafficListProject(t, "image/png", "application/json", "", "text/html", "image/svg+xml")

		response, body := p.get(t, "/traffic?exclude=image/*&exclude="+url.QueryEscape("Text/HTML; charset=utf-8"))

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d %s", http.StatusOK, response.Code, response.Body)
		}
		// Each page is oldest first.
		if want := []uuid.UUID{p.ids[1], p.ids[2]}; !reflect.DeepEqual(body.ids(), want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, body.ids())
		}
		if body.AsOf == nil || *body.AsOf != p.ids[4] {
			t.Fatalf("\nwanted:\nas_of %v\ngot:\n%v", p.ids[4], body.AsOf)
		}
	})

	t.Run("should return 400 invalid_query naming an invalid exclusion", func(t *testing.T) {
		p := setupTrafficListProject(t)

		response, _ := p.get(t, "/traffic?exclude="+url.QueryEscape("*/json"))

		if response.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusBadRequest, response.Code)
		}
		want := `{"error":"invalid_query","message":"invalid content-type exclusion \"*/json\": * may only stand for a whole subtype, as in image/*"}` + "\n"
		if got := response.Body.String(); got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should page forward and back under one as_of", func(t *testing.T) {
		p := setupTrafficListProject(t, "text/plain", "text/plain", "text/plain", "text/plain", "text/plain")

		_, first := p.get(t, "/traffic?limit=2")
		if want := []uuid.UUID{p.ids[3], p.ids[4]}; !reflect.DeepEqual(first.ids(), want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, first.ids())
		}
		if first.NextCursor == nil || first.PrevCursor != nil {
			t.Fatalf("\nwanted:\nnext_cursor only\ngot:\nnext %v prev %v", first.NextCursor, first.PrevCursor)
		}
		_ = p.insert(t, "text/plain")
		asOf := first.AsOf.String()

		_, second := p.get(t, "/traffic?limit=2&as_of="+asOf+"&cursor="+url.QueryEscape(*first.NextCursor))
		if want := []uuid.UUID{p.ids[1], p.ids[2]}; !reflect.DeepEqual(second.ids(), want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, second.ids())
		}
		if second.PrevCursor == nil || second.AsOf == nil || second.AsOf.String() != asOf {
			t.Fatalf("\nwanted:\nprev_cursor and as_of %s\ngot:\nprev %v as_of %v", asOf, second.PrevCursor, second.AsOf)
		}

		_, back := p.get(t, "/traffic?limit=5&direction=backward&as_of="+asOf+"&cursor="+url.QueryEscape(*second.PrevCursor))
		if want := []uuid.UUID{p.ids[3], p.ids[4]}; !reflect.DeepEqual(back.ids(), want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, back.ids())
		}
		if back.PrevCursor != nil {
			t.Fatalf("\nwanted:\nnull prev_cursor at the start\ngot:\n%v", *back.PrevCursor)
		}
	})

	t.Run("should sort the list and launchpad entries by order_by", func(t *testing.T) {
		p := setupTrafficListProject(t, "b/b", "a/a", "c/c")
		launchpadID, err := p.repo.CreateLaunchpad("lp", "")
		if err != nil {
			t.Fatalf("creating launchpad: %v", err)
		}
		for _, id := range p.ids {
			if err := p.repo.LinkRequestToLaunchpad(id, launchpadID); err != nil {
				t.Fatalf("linking: %v", err)
			}
		}

		// The display order is a, b, c; a page's items come last row first.
		response, body := p.get(t, "/traffic?order_by=content_type")
		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d %s", http.StatusOK, response.Code, response.Body)
		}
		if want := []uuid.UUID{p.ids[2], p.ids[0], p.ids[1]}; !reflect.DeepEqual(body.ids(), want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, body.ids())
		}

		response, body = p.get(t, "/launchpad/"+launchpadID.String()+"?order_by="+url.QueryEscape("content_type desc"))
		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d %s", http.StatusOK, response.Code, response.Body)
		}
		if want := []uuid.UUID{p.ids[2], p.ids[0], p.ids[1]}; !reflect.DeepEqual(body.ids(), want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, body.ids())
		}

		for _, path := range []string{"/traffic?order_by=size", "/launchpad/" + launchpadID.String() + "?order_by=size", "/traffic/query?order_by=size"} {
			response, _ = p.get(t, path)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"invalid_query"`) || !strings.Contains(response.Body.String(), `"position":1`) {
				t.Fatalf("%s\nwanted:\n400 invalid_query at position 1\ngot:\n%d %s", path, response.Code, response.Body)
			}
		}
	})

	t.Run("should apply the exclusion to launchpad entries", func(t *testing.T) {
		p := setupTrafficListProject(t, "image/png", "application/json")
		launchpadID, err := p.repo.CreateLaunchpad("lp", "")
		if err != nil {
			t.Fatalf("creating launchpad: %v", err)
		}
		for _, id := range p.ids {
			if err := p.repo.LinkRequestToLaunchpad(id, launchpadID); err != nil {
				t.Fatalf("linking: %v", err)
			}
		}

		response, body := p.get(t, "/launchpad/"+launchpadID.String()+"?exclude=image/*")

		if response.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d %s", http.StatusOK, response.Code, response.Body)
		}
		if want := []uuid.UUID{p.ids[1]}; !reflect.DeepEqual(body.ids(), want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, body.ids())
		}

		response, _ = p.get(t, "/launchpad/"+launchpadID.String()+"?exclude=ima*")
		if response.Code != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusBadRequest, response.Code)
		}
	})
}
