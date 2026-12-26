package streamorigin

import (
	"bytes"
	"compress/gzip"
	"io"
	"strings"

	"github.com/tfkr-ae/marasi/internal/conformance/h2"
)

// A body whose head names a gzip Content-Encoding is compressed
// as a whole by its sender, which flushes its compressor after each stream
// message so the receiver can read each as it arrives. The recording cuts
// the inflated body into stream messages, so a proxy that compresses the
// body again with its own compressor still matches message for message;
// the compressed bytes are recorded whole at the end, as a KindCoded
// arrival, where a proxy that terminates the coding on each leg differs.

// gzipped reports whether a header section's Content-Encoding is gzip.
func gzipped(fields []h2.Field) bool {
	for _, f := range fields {
		if strings.EqualFold(f.Name, "content-encoding") {
			return strings.EqualFold(strings.TrimSpace(f.Value), "gzip")
		}
	}
	return false
}

// codingSender compresses the messages a side sends when its head names
// gzip, flushing after each and ending the compressed stream with the
// body.
type codingSender struct {
	sender
	buf bytes.Buffer
	w   *gzip.Writer
}

func (c *codingSender) head(fields []h2.Field, end bool) error {
	if gzipped(fields) {
		c.w = gzip.NewWriter(&c.buf)
		// A name in the header makes the sender's bytes its own: a proxy
		// that compresses again writes none.
		c.w.Name = "origin"
	}
	return c.sender.head(fields, end)
}

func (c *codingSender) message(data []byte, end bool) error {
	if c.w == nil {
		return c.sender.message(data, end)
	}
	c.w.Write(data)
	if end {
		c.w.Close()
	} else {
		c.w.Flush()
	}
	out := bytes.Clone(c.buf.Bytes())
	c.buf.Reset()
	return c.sender.message(out, end)
}

// inflated is what coded inflates to so far: a stream not yet ended
// inflates as far as its bytes go.
func inflated(coded []byte) []byte {
	r, err := gzip.NewReader(bytes.NewReader(coded))
	if err != nil {
		return nil
	}
	out, _ := io.ReadAll(r)
	return out
}
