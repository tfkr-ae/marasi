package service

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

type stubWaypointRepository struct {
	text     string
	getCalls int
	getErrAt int
}

func (repo *stubWaypointRepository) GetWaypointText() (string, error) {
	repo.getCalls++
	if repo.getErrAt == repo.getCalls {
		return "", errors.New("get failed")
	}
	return repo.text, nil
}

func (repo *stubWaypointRepository) GetWaypoints() ([]*domain.Waypoint, error) {
	text, err := repo.GetWaypointText()
	if err != nil {
		return nil, err
	}
	snap, err := domain.CompileWaypoints(text)
	if err != nil {
		return nil, err
	}
	return snap.Items(), nil
}

func (repo *stubWaypointRepository) SetWaypointText(text string) (bool, error) {
	snap, err := domain.CompileWaypoints(text)
	if err != nil {
		return false, err
	}
	if repo.text == snap.Text() {
		return false, nil
	}
	repo.text = snap.Text()
	return true, nil
}

func (repo *stubWaypointRepository) CreateWaypoint(hostname, override string) error {
	updated, err := domain.AddWaypointToText(repo.text, hostname, override)
	if err != nil {
		return err
	}
	repo.text = updated
	return nil
}

func (repo *stubWaypointRepository) UpdateWaypoint(hostname, override string) (bool, error) {
	updated, changed, err := domain.UpdateWaypointInText(repo.text, hostname, override)
	if err != nil || !changed {
		return false, err
	}
	repo.text = updated
	return true, nil
}

func (repo *stubWaypointRepository) DeleteWaypoint(hostname string) error {
	updated, err := domain.RemoveWaypointFromText(repo.text, hostname)
	if err != nil {
		return err
	}
	repo.text = updated
	return nil
}

func TestWaypointControlRoutes(t *testing.T) {
	t.Parallel()

	t.Run("should list waypoints in hostname order with raw text without publishing an event", func(t *testing.T) {
		repo := &stubWaypointRepository{text: "# lab\n127.0.0.1:9000 z.example:443\n127.0.0.1:8080 a.example:80\n"}
		server, _ := newWaypointServer(t, repo)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		response := requestControlAPI(server, http.MethodGet, "/waypoint", "")
		assertControlAPIResponse(t, response, http.StatusOK, `{"items":[{"hostname":"a.example:80","override":"127.0.0.1:8080"},{"hostname":"z.example:443","override":"127.0.0.1:9000"}],"text":"# lab\n127.0.0.1:9000 z.example:443\n127.0.0.1:8080 a.example:80\n"}`+"\n")
		assertNoEvent(t, subscriber)
	})

	t.Run("should return an empty list and empty text", func(t *testing.T) {
		server, _ := newWaypointServer(t, &stubWaypointRepository{})
		assertControlAPIResponse(t, requestControlAPI(server, http.MethodGet, "/waypoint", ""), http.StatusOK, `{"items":[],"text":""}`+"\n")
	})

	t.Run("should trim add with optional port, sync live snapshot, and publish items and text", func(t *testing.T) {
		repo := &stubWaypointRepository{text: "# keep\n127.0.0.1:9000 z.example:443\n"}
		server, proxy := newWaypointServer(t, repo)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		response := requestControlAPI(server, http.MethodPost, "/waypoint", `{"hostname":"  a.example  ","override":"  ::1  "}`)
		want := `{"items":[{"hostname":"a.example","override":"::1"},{"hostname":"z.example:443","override":"127.0.0.1:9000"}],"text":"# keep\n127.0.0.1:9000 z.example:443\n::1 a.example\n"}`
		assertControlAPIResponse(t, response, http.StatusOK, want+"\n")
		if proxy.Waypoints["a.example"] != "::1" || repo.getCalls != 2 {
			t.Fatalf("\nwanted:\nsynced live waypoint after persist\ngot:\nmap %v, get calls %d", proxy.Waypoints, repo.getCalls)
		}
		assertEvent(t, subscriber, "waypoint.added", want)
	})

	t.Run("should reject a case-insensitive duplicate without publishing an event", func(t *testing.T) {
		repo := &stubWaypointRepository{text: "127.0.0.1:8080 Example.Com:443\n"}
		server, _ := newWaypointServer(t, repo)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		response := requestControlAPI(server, http.MethodPost, "/waypoint", `{"hostname":" example.com:443 ","override":"127.0.0.1:9000"}`)
		assertControlAPIError(t, response, http.StatusConflict, "waypoint_already_exists")
		if repo.text != "127.0.0.1:8080 Example.Com:443\n" {
			t.Fatal("duplicate add replaced the existing waypoint")
		}
		assertNoEvent(t, subscriber)
	})

	t.Run("should surgically update multi-host lines preserving comments and publish text", func(t *testing.T) {
		repo := &stubWaypointRepository{text: "# group\n10.0.0.5 a.example b.example # shared\n"}
		server, proxy := newWaypointServer(t, repo)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		response := requestControlAPI(server, http.MethodPost, "/waypoint/update", `{"hostname":" a.example ","override":" [::1]:8443 "}`)
		want := `{"items":[{"hostname":"a.example","override":"[::1]:8443"},{"hostname":"b.example","override":"10.0.0.5"}],"text":"# group\n10.0.0.5 b.example # shared\n[::1]:8443 a.example\n"}`
		assertControlAPIResponse(t, response, http.StatusOK, want+"\n")
		if proxy.Waypoints["a.example"] != "[::1]:8443" || repo.getCalls != 2 {
			t.Fatalf("\nwanted:\nsynced updated waypoint before response\ngot:\nmap %v, get calls %d", proxy.Waypoints, repo.getCalls)
		}
		assertEvent(t, subscriber, "waypoint.updated", want)
	})

	t.Run("should return the current list without an event when the override is unchanged", func(t *testing.T) {
		repo := &stubWaypointRepository{text: "127.0.0.1:8080 example.com:443"}
		server, _ := newWaypointServer(t, repo)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		response := requestControlAPI(server, http.MethodPost, "/waypoint/update", `{"hostname":"example.com:443","override":"127.0.0.1:8080"}`)
		assertControlAPIResponse(t, response, http.StatusOK, `{"items":[{"hostname":"example.com:443","override":"127.0.0.1:8080"}],"text":"127.0.0.1:8080 example.com:443"}`+"\n")
		if repo.getCalls != 1 {
			t.Fatalf("\nwanted:\none list read and no sync\ngot:\n%d reads", repo.getCalls)
		}
		assertNoEvent(t, subscriber)
	})

	t.Run("should surgically remove a waypoint from a multi-host line and publish remaining list and text", func(t *testing.T) {
		repo := &stubWaypointRepository{text: "10.0.0.5 a.example z.example # keep\n"}
		server, proxy := newWaypointServer(t, repo)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		response := requestControlAPI(server, http.MethodDelete, "/waypoint", `{"hostname":" z.example "}`)
		want := `{"items":[{"hostname":"a.example","override":"10.0.0.5"}],"text":"10.0.0.5 a.example # keep\n"}`
		assertControlAPIResponse(t, response, http.StatusOK, want+"\n")
		if _, exists := proxy.Waypoints["z.example"]; exists || repo.getCalls != 2 {
			t.Fatalf("\nwanted:\nsynced removal before response\ngot:\nmap %v, get calls %d", proxy.Waypoints, repo.getCalls)
		}
		assertEvent(t, subscriber, "waypoint.removed", want)
	})

	t.Run("should replace full hosts text via PUT /waypoint/text and publish waypoint.updated when changed", func(t *testing.T) {
		repo := &stubWaypointRepository{}
		server, proxy := newWaypointServer(t, repo)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		body := `{"text":"# lab\r\n10.0.0.5 lab-box\r\nlab-box app.internal api.internal # vhosts\r\n"}`
		response := requestControlAPI(server, http.MethodPut, "/waypoint/text", body)
		want := `{"items":[{"hostname":"api.internal","override":"lab-box"},{"hostname":"app.internal","override":"lab-box"},{"hostname":"lab-box","override":"10.0.0.5"}],"text":"# lab\n10.0.0.5 lab-box\nlab-box app.internal api.internal # vhosts\n"}`
		assertControlAPIResponse(t, response, http.StatusOK, want+"\n")
		assertEvent(t, subscriber, "waypoint.updated", want)

		got, ok := proxy.WaypointSnapshot().Resolve("app.internal:443")
		if !ok || got != "10.0.0.5:443" {
			t.Fatalf("\nwanted:\nchained resolution 10.0.0.5:443\ngot:\n(%q, %v)", got, ok)
		}

		// Re-submitting identical text is a no-op with no event.
		response2 := requestControlAPI(server, http.MethodPut, "/waypoint/text", `{"text":"# lab\n10.0.0.5 lab-box\nlab-box app.internal api.internal # vhosts\n"}`)
		assertControlAPIResponse(t, response2, http.StatusOK, want+"\n")
		assertNoEvent(t, subscriber)
	})

	t.Run("should reject invalid PUT /waypoint/text with line-numbered errors leaving state unchanged", func(t *testing.T) {
		repo := &stubWaypointRepository{text: "10.0.0.5 good.internal\n"}
		server, proxy := newWaypointServer(t, repo)
		if err := proxy.SyncWaypoints(); err != nil {
			t.Fatalf("syncing initial waypoints: %v", err)
		}
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		for _, tc := range []struct {
			name     string
			text     string
			wantLine int
			wantSub  string
		}{
			{
				name:     "malformed line",
				text:     "10.0.0.5 ok.internal\nhttps://10.0.0.6 bad.internal\n",
				wantLine: 2,
				wantSub:  "scheme",
			},
			{
				name:     "duplicate key",
				text:     "10.0.0.5 app.internal\n10.0.0.6 APP.INTERNAL\n",
				wantLine: 2,
				wantSub:  "line 1",
			},
			{
				name:     "cycle",
				text:     "b.internal a.internal\na.internal b.internal\n",
				wantLine: 2,
				wantSub:  "cycle",
			},
		} {
			t.Run("should reject "+tc.name, func(t *testing.T) {
				encoded, _ := json.Marshal(map[string]string{"text": tc.text})
				response := requestControlAPI(server, http.MethodPut, "/waypoint/text", string(encoded))
				if response.Code != http.StatusBadRequest {
					t.Fatalf("\nwanted:\n400\ngot:\n%d %s", response.Code, response.Body.String())
				}
				var payload invalidWaypointResponse
				if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
					t.Fatalf("decoding error response: %v", err)
				}
				if payload.Error != "invalid_waypoint_request" || len(payload.Errors) == 0 || payload.Errors[0].Line != tc.wantLine || !strings.Contains(payload.Errors[0].Message, tc.wantSub) {
					t.Fatalf("\nwanted:\ninvalid_waypoint_request line %d containing %q\ngot:\n%+v", tc.wantLine, tc.wantSub, payload)
				}
				if repo.text != "10.0.0.5 good.internal\n" {
					t.Fatalf("\nwanted:\nstored text unchanged\ngot:\n%q", repo.text)
				}
				if resolved, ok := proxy.WaypointSnapshot().Resolve("good.internal:80"); !ok || resolved != "10.0.0.5:80" {
					t.Fatalf("\nwanted:\nlive routing unchanged\ngot:\n(%q, %v)", resolved, ok)
				}
				assertNoEvent(t, subscriber)
			})
		}
	})

	t.Run("should reject missing update and remove targets without publishing an event", func(t *testing.T) {
		for _, request := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/waypoint/update", `{"hostname":"missing.example:443","override":"127.0.0.1:8080"}`},
			{http.MethodDelete, "/waypoint", `{"hostname":"missing.example:443"}`},
		} {
			server, _ := newWaypointServer(t, &stubWaypointRepository{})
			subscriber := server.events.subscribe()
			response := requestControlAPI(server, request.method, request.path, request.body)
			assertControlAPIError(t, response, http.StatusNotFound, "not_found")
			assertNoEvent(t, subscriber)
			server.events.unsubscribe(subscriber)
		}
	})

	t.Run("should reject invalid requests without publishing an event", func(t *testing.T) {
		invalid := []string{
			``, `null`, `{}`, `{"hostname":"example.com:443"}`, `{"override":"127.0.0.1:8080"}`,
			`{"hostname":null,"override":"127.0.0.1:8080"}`,
			`{"hostname":"example.com:443","override":null}`,
			`{"hostname":" ","override":"127.0.0.1:8080"}`,
			`{"hostname":"https://example.com","override":"127.0.0.1:8080"}`,
			`{"hostname":"example.com:443","override":"127.0.0.1:70000"}`,
			`{"hostname":"example.com:443","override":"example.com:443"}`,
			`{"hostname":"example.com:443","override":"127.0.0.1:8080","extra":true}`,
			`{"hostname":"example.com:443","override":"127.0.0.1:8080"} {}`,
		}
		for _, path := range []string{"/waypoint", "/waypoint/update"} {
			for _, body := range invalid {
				initial := ""
				if path == "/waypoint/update" {
					initial = "127.0.0.1:9999 example.com:443\n"
				}
				server, _ := newWaypointServer(t, &stubWaypointRepository{text: initial})
				subscriber := server.events.subscribe()
				response := requestControlAPI(server, http.MethodPost, path, body)
				if response.Code != http.StatusBadRequest {
					t.Fatalf("%s body %s:\nwanted:\n400\ngot:\n%d %s", path, body, response.Code, response.Body.String())
				}
				var payload struct {
					Error string `json:"error"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil || payload.Error != "invalid_waypoint_request" {
					t.Fatalf("%s body %s:\nwanted:\ninvalid_waypoint_request\ngot:\n%s", path, body, response.Body.String())
				}
				assertNoEvent(t, subscriber)
				server.events.unsubscribe(subscriber)
			}
		}
	})

	t.Run("should reject invalid remove and text requests without publishing an event", func(t *testing.T) {
		for _, body := range []string{
			``, `null`, `{}`, `{"hostname":null}`, `{"hostname":" "}`, `{"hostname":"https://example.com"}`,
			`{"hostname":"example.com:443","override":"127.0.0.1:8080"}`,
			`{"hostname":"example.com:443"} {}`,
		} {
			server, _ := newWaypointServer(t, &stubWaypointRepository{})
			subscriber := server.events.subscribe()
			response := requestControlAPI(server, http.MethodDelete, "/waypoint", body)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("DELETE body %s:\nwanted:\n400\ngot:\n%d %s", body, response.Code, response.Body.String())
			}
			assertNoEvent(t, subscriber)
			server.events.unsubscribe(subscriber)
		}
		for _, body := range []string{``, `null`, `{}`, `{"text":null}`, `{"text":123}`, `{"text":"","extra":true}`} {
			server, _ := newWaypointServer(t, &stubWaypointRepository{})
			subscriber := server.events.subscribe()
			response := requestControlAPI(server, http.MethodPut, "/waypoint/text", body)
			assertControlAPIError(t, response, http.StatusBadRequest, "invalid_waypoint_request")
			assertNoEvent(t, subscriber)
			server.events.unsubscribe(subscriber)
		}
	})

	t.Run("should report a missing repository", func(t *testing.T) {
		proxy, err := marasi.New()
		if err != nil {
			t.Fatalf("creating proxy: %v", err)
		}
		server := newTestServer(proxy, func() {})
		assertControlAPIError(t, requestControlAPI(server, http.MethodGet, "/waypoint", ""), http.StatusNotFound, "not_found")
		assertControlAPIError(t, requestControlAPI(server, http.MethodPut, "/waypoint/text", `{"text":""}`), http.StatusNotFound, "not_found")
		assertControlAPIError(t, requestControlAPI(server, http.MethodPost, "/waypoint", `{"hostname":"example.com:443","override":"127.0.0.1:8080"}`), http.StatusNotFound, "not_found")
		assertControlAPIError(t, requestControlAPI(server, http.MethodPost, "/waypoint/update", `{"hostname":"example.com:443","override":"127.0.0.1:8080"}`), http.StatusNotFound, "not_found")
		assertControlAPIError(t, requestControlAPI(server, http.MethodDelete, "/waypoint", `{"hostname":"example.com:443"}`), http.StatusNotFound, "not_found")
	})

	t.Run("should return an internal error and no event when sync fails after persist", func(t *testing.T) {
		repo := &stubWaypointRepository{getErrAt: 1}
		server, proxy := newWaypointServer(t, repo)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		response := requestControlAPI(server, http.MethodPost, "/waypoint", `{"hostname":"example.com:443","override":"127.0.0.1:8080"}`)
		assertControlAPIError(t, response, http.StatusInternalServerError, "internal_server_error")
		if repo.text != "127.0.0.1:8080 example.com:443" || len(proxy.Waypoints) != 0 {
			t.Fatalf("\nwanted:\npersisted waypoint and unchanged live map\ngot:\ntext %q, map %v", repo.text, proxy.Waypoints)
		}
		assertNoEvent(t, subscriber)
	})

	t.Run("should return an internal error and no event when update or remove sync fails after persist", func(t *testing.T) {
		for _, request := range []struct {
			name     string
			method   string
			path     string
			body     string
			wantText string
		}{
			{
				name:     "update",
				method:   http.MethodPost,
				path:     "/waypoint/update",
				body:     `{"hostname":"example.com:443","override":"127.0.0.1:9000"}`,
				wantText: "127.0.0.1:9000 example.com:443",
			},
			{
				name:     "remove",
				method:   http.MethodDelete,
				path:     "/waypoint",
				body:     `{"hostname":"example.com:443"}`,
				wantText: "",
			},
		} {
			t.Run("should fail sync after "+request.name, func(t *testing.T) {
				repo := &stubWaypointRepository{
					text:     "127.0.0.1:8080 example.com:443",
					getErrAt: 1,
				}
				server, proxy := newWaypointServer(t, repo)
				subscriber := server.events.subscribe()
				defer server.events.unsubscribe(subscriber)

				response := requestControlAPI(server, request.method, request.path, request.body)
				assertControlAPIError(t, response, http.StatusInternalServerError, "internal_server_error")
				if repo.text != request.wantText || len(proxy.Waypoints) != 0 {
					t.Fatalf("\nwanted:\npersisted text %q and unchanged live map\ngot:\ntext %q, map %v", request.wantText, repo.text, proxy.Waypoints)
				}
				assertNoEvent(t, subscriber)
			})
		}
	})
}

func newWaypointServer(t *testing.T, repo *stubWaypointRepository) (*Server, *marasi.Proxy) {
	t.Helper()
	proxy, err := marasi.New()
	if err != nil {
		t.Fatalf("creating proxy: %v", err)
	}
	proxy.WaypointRepo = repo
	return newTestServer(proxy, func() {}), proxy
}
