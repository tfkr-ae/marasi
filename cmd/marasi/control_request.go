package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

// runControlRequest sends one request to the instance's control socket and
// returns the response body of a 200. Any other status is an error naming
// operation. SIGINT or SIGTERM cancels the request.
func runControlRequest(cmd *cobra.Command, method, path, operation string, body []byte) ([]byte, error) {
	return runControlRequestStatus(cmd, method, path, operation, body, http.StatusOK)
}

// runControlRequestStatus is runControlRequest for a route whose success
// status is wantStatus rather than 200.
func runControlRequestStatus(cmd *cobra.Command, method, path, operation string, body []byte, wantStatus int) ([]byte, error) {
	var requestBody io.Reader
	if body != nil {
		requestBody = bytes.NewReader(body)
	}
	return sendControlRequest(cmd, method, path, operation, "application/json", requestBody, wantStatus)
}

// runControlRequestWithHeaders is runControlRequest with additional request
// headers such as If-Match.
func runControlRequestWithHeaders(cmd *cobra.Command, method, path, operation string, headers http.Header, body []byte) ([]byte, error) {
	var requestBody io.Reader
	if body != nil {
		requestBody = bytes.NewReader(body)
	}
	return sendControlRequestWithHeaders(cmd, method, path, operation, "application/json", headers, requestBody, http.StatusOK)
}

// sendControlRequest is runControlRequestStatus for a body of any content
// type, streamed from body rather than held in memory.
func sendControlRequest(cmd *cobra.Command, method, path, operation, contentType string, body io.Reader, wantStatus int) ([]byte, error) {
	return sendControlRequestWithHeaders(cmd, method, path, operation, contentType, nil, body, wantStatus)
}

// sendControlRequestWithHeaders is sendControlRequest with additional request
// headers such as If-Match.
func sendControlRequestWithHeaders(cmd *cobra.Command, method, path, operation, contentType string, headers http.Header, body io.Reader, wantStatus int) ([]byte, error) {
	ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	response, err := callInstanceWithHeaders(ctx, method, path, contentType, headers, body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == wantStatus {
		return response.Body, nil
	}
	if response.StatusCode == http.StatusOK {
		return nil, fmt.Errorf("%s: unexpected status %s", operation, response.Status)
	}
	return nil, rejectInstanceStatus(operation, response, true)
}

// runMutation is runControlRequest for a command that prints one confirmation
// line, or the JSON body for --json.
func runMutation(cmd *cobra.Command, method, path, operation string, body []byte, confirmation string) error {
	response, err := runControlRequest(cmd, method, path, operation, body)
	if err != nil {
		return err
	}
	return writeConfirmation(cmd, response, "%s\n", confirmation)
}

// runEntityRequest sends payload, named what in an encoding error, as JSON, or
// no body when it is nil, and returns the response body of a 200. reject
// decides how much of any other response human output shows. SIGINT or SIGTERM
// cancels the request.
func runEntityRequest(cmd *cobra.Command, method, path, operation, what string, payload any, reject func(string, instanceResponse, bool) error) ([]byte, error) {
	ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var requestBody io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("encoding %s: %w", what, err)
		}
		requestBody = bytes.NewReader(encoded)
	}
	response, err := callInstance(ctx, method, path, "application/json", requestBody)
	if err != nil {
		return nil, err
	}
	if err := reject(operation, response, jsonOutput); err != nil {
		return nil, err
	}
	return response.Body, nil
}
