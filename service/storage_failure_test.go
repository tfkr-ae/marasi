package service

import (
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
)

func TestPairLookupStorageFailure(t *testing.T) {
	t.Parallel()

	conn, err := db.New(t.TempDir()+"/failure.marasi", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	repo := db.NewProxyRepo(conn)
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	const id = "0193802f-f0e7-73d9-a764-06d21e367809"
	launchpads := &stubLaunchpadRepository{items: map[uuid.UUID]*domain.Launchpad{uuid.MustParse(id): {ID: uuid.MustParse(id)}}}
	server := newTestServer(&marasi.Proxy{TrafficRepo: repo, StreamRepo: repo, LaunchpadRepo: launchpads}, func() {})
	for _, tt := range []struct{ method, path, body string }{
		{http.MethodPut, "/notes/" + id, `{"note":"x"}`},
		{http.MethodDelete, "/notes/" + id, ""},
		{http.MethodPost, "/launchpad/" + id + "/link", `{"request_id":"` + id + `"}`},
		{http.MethodGet, "/stream/" + id + "/message", ""},
	} {
		t.Run("should answer 500 for "+tt.method+" "+tt.path, func(t *testing.T) {
			response := requestControlAPI(server, tt.method, tt.path, tt.body)
			assertControlAPIResponse(t, response, http.StatusInternalServerError, "{\"error\":\"internal_server_error\"}\n")
		})
	}
}
