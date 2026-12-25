package service

import (
	"net/http"
	"net/url"
	"testing"
)

func TestTrafficQueryValidateRoute(t *testing.T) {
	t.Parallel()

	for _, query := range []string{
		"exclude=text/html&exclude=" + url.QueryEscape("*/json"),
	} {
		t.Run("should return the GET /traffic invalid_query body for "+query, func(t *testing.T) {
			p := setupTrafficListProject(t, "text/plain")
			listed, _ := p.get(t, "/traffic?"+query)

			response, _ := p.get(t, "/traffic/query?"+query)

			if response.Code != http.StatusBadRequest {
				t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusBadRequest, response.Code)
			}
			if got, want := response.Body.String(), listed.Body.String(); got != want {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
			}
		})
	}

}
