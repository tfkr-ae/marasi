package armory

import (
	"errors"
	"testing"

	"github.com/tfkr-ae/marasi/rawhttp"
)

func TestValidateH2Head(t *testing.T) {
	t.Run("should refuse a malformed field after the authority", func(t *testing.T) {
		if err := validateH2Head("POST /api HTTP/2\r\n:authority: example.com\r\nbad-header-no-colon"); err == nil {
			t.Fatal("\nwanted:\nan error\ngot:\nnil")
		}
	})

	t.Run("should not take the pseudo-header :host for a host", func(t *testing.T) {
		if err := validateH2Head("POST /api HTTP/2\r\n:host: example.com"); !errors.Is(err, rawhttp.ErrMissingHost) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", rawhttp.ErrMissingHost, err)
		}
	})

	t.Run("should accept an authority, a host or an absolute target", func(t *testing.T) {
		for _, head := range []string{"GET / HTTP/2\r\n:authority: example.com\r\na: b", "GET / HTTP/2\nHost: example.com", "GET https://example.com/ HTTP/2"} {
			if err := validateH2Head(head); err != nil {
				t.Errorf("%q\nwanted:\nnil\ngot:\n%v", head, err)
			}
		}
	})
}
