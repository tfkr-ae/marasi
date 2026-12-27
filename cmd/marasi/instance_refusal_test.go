package main

import (
	"net/http"
	"testing"
)

func TestRejectInstanceStatusExplainsRefusals(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		response instanceResponse
		want     string
	}{
		{
			name:     "should show a 404 message naming the missing pair",
			response: instanceResponse{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: []byte(`{"error":"not_found","message":"pair P is not in the open project; nothing was created"}`)},
			want:     "creating finding: not_found: pair P is not in the open project; nothing was created",
		},
		{
			name:     "should show the bare status for a 404 without a message",
			response: instanceResponse{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: []byte(`{"error":"not_found"}`)},
			want:     "creating finding: 404 Not Found",
		},
		{
			name:     "should show a 409 project_changed refusal in human mode",
			response: instanceResponse{StatusCode: http.StatusConflict, Status: "409 Conflict", Body: []byte(`{"error":"project_changed","message":"open project does not match X-Marasi-Project-Token"}`)},
			want:     "creating finding: project_changed: open project does not match X-Marasi-Project-Token",
		},
		{
			name:     "should show a 409 extension_changed refusal in human mode",
			response: instanceResponse{StatusCode: http.StatusConflict, Status: "409 Conflict", Body: []byte(`{"error":"extension_changed","message":"extension state does not match X-Marasi-Extension-Token"}`)},
			want:     "creating finding: extension_changed: extension state does not match X-Marasi-Extension-Token",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := rejectInstanceStatus("creating finding", test.response, false)
			if err == nil || err.Error() != test.want {
				t.Fatalf("\nwanted:\n%s\ngot:\n%v", test.want, err)
			}
		})
	}
}
