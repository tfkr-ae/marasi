package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExtensionApproveSlowBody(t *testing.T) {
	t.Parallel()

	t.Run("should not hold up a project switch while a client sends its approval", func(t *testing.T) {
		server, lifecycle, dir, _ := newProjectOpenServer(t)
		installed := installTestArchive(t, server, reviewedPackage("tfkr/slow", "1.0.0"))

		body, send := io.Pipe()
		response := httptest.NewRecorder()
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/extensions/"+installed.ID.String()+"/approve", body))
		}()
		// The write returns once the handler reads the body.
		if _, err := io.WriteString(send, `{"digest":`); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := lifecycle.Open(ctx, canonicalProjectPath(t, filepath.Join(dir, "other.marasi")))
		if _, writeErr := io.WriteString(send, fmt.Sprintf(`%q}`, installed.Digest)); writeErr != nil {
			t.Fatal(writeErr)
		}
		send.Close()
		<-answered
		if err != nil {
			t.Fatalf("\nwanted:\nthe other project open\ngot:\n%v", err)
		}
		// The approval arrived for a project without that extension.
		if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "not_found") {
			t.Fatalf("\nwanted:\n404 not_found\ngot:\n%d %s", response.Code, response.Body.String())
		}
	})
}
