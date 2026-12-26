package h2origin

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/tfkr-ae/marasi/internal/conformance/h2"
)

func TestOriginRun_AwaitWhenTheConnectionEnds(t *testing.T) {
	run := func(t *testing.T, ended bool) (time.Duration, int) {
		t.Helper()
		near, far := net.Pipe()
		defer near.Close()
		defer far.Close()
		sent := make(chan int, 1)
		go func() {
			raw, _ := io.ReadAll(far)
			sent <- len(raw)
		}()
		recorder := h2.NewRecorder("h2")
		recorder.Open(1)
		if ended {
			var wire bytes.Buffer
			framer := http2.NewFramer(&wire, &wire)
			if err := framer.WriteData(1, true, nil); err != nil {
				t.Fatal(err)
			}
			frame, err := framer.ReadFrame()
			if err != nil {
				t.Fatal(err)
			}
			if err := recorder.Frame(frame); err != nil {
				t.Fatal(err)
			}
		}
		o := &origin{script: []Step{Await(), Reset(0, http2.ErrCodeCancel)}, timeout: 5 * time.Second}
		changed, read := make(chan struct{}, 1), make(chan struct{})
		close(read) // and nothing signals changed after it
		started := time.Now()
		o.run(&originConn{conn: near, recorder: recorder}, &frameWriter{framer: http2.NewFramer(near, near)}, newWindows(), changed, read)
		took := time.Since(started)
		near.Close()
		return took, <-sent
	}

	t.Run("should stop at once when the awaited stream never ended", func(t *testing.T) {
		if took, sent := run(t, false); took > time.Second || sent != 0 {
			t.Fatalf("\nwanted:\nan immediate stop with nothing sent\ngot:\n%s, %d bytes", took, sent)
		}
	})

	t.Run("should go on with the script when the awaited stream ended with the connection", func(t *testing.T) {
		if _, sent := run(t, true); sent == 0 {
			t.Fatal("\nwanted:\nthe next step sent\ngot:\nnothing")
		}
	})
}
