package rawhttp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
)

// ErrMissingHeaderEnd is returned when a raw request or response has no blank
// line between its headers and its body.
var ErrMissingHeaderEnd = errors.New("no blank line ends the headers")

// ErrMissingHost is returned when a raw request names no origin to send it to.
var ErrMissingHost = errors.New("host header not found or is empty")

// IsHTTP2Text reports whether raw's request line names HTTP/2, the text form
// the proxy sends over HTTP/2 (docs/adr/2026-11-19-marasi-owns-its-http2-framing.md).
func IsHTTP2Text(raw string) bool {
	line, _, _ := strings.Cut(raw, "\n")
	return strings.HasSuffix(strings.TrimSuffix(line, "\r"), " HTTP/2")
}

// DumpResponse will take a *http.Response, dumps the raw response and reset the body so it can be consumed.
func DumpResponse(res *http.Response) ([]byte, error) {
	responseDump, err := httputil.DumpResponse(res, false)
	if err != nil {
		return []byte{}, fmt.Errorf("dumping response: %w", err)
	}

	if res.Body == nil {
		return responseDump, nil
	}
	bodyBytes, err := io.ReadAll(res.Body)
	if err != nil {
		return []byte{}, fmt.Errorf("reading response body: %w", err)
	}
	res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(bodyBytes))

	return Assemble(responseDump, bodyBytes), nil
}

// DumpRequest takes a *http.Request, dumps the raw request and resets the body so it can be consumed.
func DumpRequest(req *http.Request) ([]byte, error) {
	var bodyBytes []byte
	if req.Body != nil {
		var err error
		if bodyBytes, err = io.ReadAll(req.Body); err != nil {
			return []byte{}, fmt.Errorf("reading request body: %w", err)
		}
		req.Body.Close()
	}
	head := req
	if length := strconv.Itoa(len(bodyBytes)); req.Header.Get("Content-Length") != "" && req.Header.Get("Content-Length") != length {
		// A modifier changed the body without the header, which the
		// writer frames from ContentLength: dump the length that is sent.
		copied := *req
		copied.Header = req.Header.Clone()
		copied.Header.Set("Content-Length", length)
		head = &copied
	}
	requestDump, err := httputil.DumpRequest(head, false)
	if err != nil {
		return []byte{}, fmt.Errorf("dumping request: %w", err)
	}
	// An empty body goes back as http.NoBody, or net/http sends it chunked.
	if len(bodyBytes) == 0 {
		req.Body = http.NoBody
	} else {
		req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}

	return Assemble(requestDump, bodyBytes), nil
}

// Assemble returns a message's raw text: its head followed by its body.
// head ends with the empty line that ends the header section.
func Assemble(head, body []byte) []byte {
	raw := make([]byte, 0, len(head)+len(body))
	raw = append(append(raw, head...), body...)
	return raw
}

// splitHead splits raw at its first empty line, ended by CRLF or LF, into the
// head, without its last line end, and the body as it is.
func splitHead(raw []byte) (head, body []byte, ok bool) {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\n' {
			continue
		}
		rest := bytes.TrimPrefix(raw[i+1:], []byte("\r"))
		if len(rest) > 0 && rest[0] == '\n' {
			return bytes.TrimSuffix(raw[:i], []byte("\r")), rest[1:], true
		}
	}
	return nil, nil, false
}

// Takes a raw request / response and updates the content-length to match the body length. The body is kept as it is.
func RecalculateContentLength(raw []byte) (updated []byte, err error) {
	if headers, body, ok := splitHead(raw); ok {
		headers = bytes.ReplaceAll(headers, []byte("\r\n"), []byte("\n"))

		headerLines := bytes.Split(headers, []byte("\n"))
		newHeaders := make([][]byte, 0, len(headerLines)+1)
		for _, line := range headerLines {
			if !bytes.HasPrefix(bytes.ToLower(line), []byte("content-length:")) {
				newHeaders = append(newHeaders, line)
			}
		}
		newContentLength := fmt.Sprintf("Content-Length: %d", len(body))
		if len(body) > 0 {
			newHeaders = append(newHeaders, []byte(newContentLength))
		}

		updatedHeaders := bytes.Join(newHeaders, []byte("\r\n"))
		updated := append(updatedHeaders, []byte("\r\n\r\n")...)
		updated = append(updated, body...)
		return updated, nil
	}
	return []byte{}, ErrMissingHeaderEnd
}

// RebuildRequest creates a new *http.Request from a raw request slice, it takes the original request context and scheme
func RebuildRequest(raw []byte, originalRequest *http.Request) (req *http.Request, err error) {
	updated, err := RecalculateContentLength(raw)
	if err != nil {
		return nil, fmt.Errorf("recalculating content length: %w", err)
	}
	req, err = http.ReadRequest(bufio.NewReader(bytes.NewReader(updated)))
	if err != nil {
		return nil, fmt.Errorf("reading raw request: %w", err)
	}
	req = req.WithContext(originalRequest.Context())
	req.URL.Host = req.Host
	req.URL.Scheme = originalRequest.URL.Scheme
	return req, nil
}

// RebuildResponse creates a new *http.response from a raw response slice
func RebuildResponse(raw []byte, req *http.Request) (res *http.Response, err error) {
	updated, err := RecalculateContentLength(raw)
	if err != nil {
		return nil, fmt.Errorf("recalculating content length: %w", err)
	}
	res, err = http.ReadResponse(bufio.NewReader(bytes.NewReader(updated)), req)
	if err != nil {
		return nil, fmt.Errorf("reading raw response: %w", err)
	}
	return res, nil
}
