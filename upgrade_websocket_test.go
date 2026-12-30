package marasi

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	marasiws "github.com/tfkr-ae/marasi/websocket"
)

func buildRawWSFrame(fin bool, rsv byte, opcode int, mask bool, maskKey [4]byte, lenMode int, payload []byte) []byte {
	b0 := byte(opcode&0x0f) | (rsv & 0x70)
	if fin {
		b0 |= 0x80
	}
	var b1 byte
	if mask {
		b1 |= 0x80
	}
	var out []byte
	out = append(out, b0)
	n := len(payload)
	switch {
	case lenMode == 126 || (lenMode == 0 && n > 125 && n <= 65535):
		out = append(out, b1|126)
		out = binary.BigEndian.AppendUint16(out, uint16(n))
	case lenMode == 127 || (lenMode == 0 && n > 65535):
		out = append(out, b1|127)
		out = binary.BigEndian.AppendUint64(out, uint64(n))
	default:
		out = append(out, b1|byte(n))
	}
	if mask {
		out = append(out, maskKey[:]...)
	}
	start := len(out)
	out = append(out, payload...)
	if mask {
		for i := range payload {
			out[start+i] ^= maskKey[i%4]
		}
	}
	return out
}

func readAllWithDeadline(t *testing.T, conn net.Conn) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	data, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("reading until EOF: %v", err)
	}
	return data
}

func assertSingleCloseFrame(t *testing.T, raw []byte, wantMasked bool, wantCode int, wantReason string) {
	t.Helper()
	r := bytes.NewReader(raw)
	frame, err := marasiws.ReadFrame(r)
	if err != nil {
		t.Fatalf("reading close frame from %x: %v", raw, err)
	}
	if r.Len() != 0 {
		t.Fatalf("unexpected trailing bytes after close frame: %x", raw[len(raw)-r.Len():])
	}
	if !frame.Fin || frame.Opcode != marasiws.OpClose {
		t.Fatalf("\nwanted:\nFIN close frame\ngot:\nfin=%v opcode=%d", frame.Fin, frame.Opcode)
	}
	if frame.Masked != wantMasked {
		t.Fatalf("\nwanted:\nmasked=%v\ngot:\nmasked=%v", wantMasked, frame.Masked)
	}
	code, reason, err := marasiws.ParseClosePayload(frame.Payload)
	if err != nil {
		t.Fatalf("parsing close payload %x: %v", frame.Payload, err)
	}
	if code != wantCode || reason != wantReason {
		t.Fatalf("\nwanted:\nclose %d %q\ngot:\nclose %d %q", wantCode, wantReason, code, reason)
	}
}

func TestOpaqueWebSocketRelay(t *testing.T) {
	t.Parallel()

	t.Run("should follow headers split across reads and 16-bit and 64-bit lengths, preserving bytes unchanged and sending close frames", func(t *testing.T) {
		clientPeer, proxyClient := net.Pipe()
		proxyUpstream, originPeer := net.Pipe()
		t.Cleanup(func() {
			_ = clientPeer.Close()
			_ = originPeer.Close()
		})

		relay := newOpaqueRelay(proxyClient, proxyUpstream, true)
		relay.closeTimeout = time.Second
		relayDone := make(chan error, 1)
		go func() {
			relayDone <- relay.runWebSocket()
		}()

		maskKey := [4]byte{0x12, 0x34, 0x56, 0x78}
		// Client sends:
		// 1. Short RSV1-set text frame, fragmented (FIN=0), followed by interleaved masked Ping, then continuation (FIN=1)
		// 2. 16-bit length binary frame (300 bytes)
		// 3. 64-bit length binary frame (70,000 bytes)
		cFrame1 := buildRawWSFrame(false, 0x40, marasiws.OpText, true, maskKey, 0, []byte("part1-"))
		cPing := buildRawWSFrame(true, 0, marasiws.OpPing, true, maskKey, 0, nil)
		cFrame2 := buildRawWSFrame(true, 0, marasiws.OpContinuation, true, maskKey, 0, []byte("part2"))
		cFrame16 := buildRawWSFrame(true, 0, marasiws.OpBinary, true, maskKey, 126, bytes.Repeat([]byte("a"), 300))
		cFrame64 := buildRawWSFrame(true, 0, marasiws.OpBinary, true, maskKey, 127, bytes.Repeat([]byte("b"), 70000))
		var wantUpstream []byte
		wantUpstream = append(wantUpstream, cFrame1...)
		wantUpstream = append(wantUpstream, cPing...)
		wantUpstream = append(wantUpstream, cFrame2...)
		wantUpstream = append(wantUpstream, cFrame16...)
		wantUpstream = append(wantUpstream, cFrame64...)

		// Origin sends:
		// 1. Unmasked 0-byte Pong
		// 2. 16-bit length unmasked binary frame (300 bytes)
		// 3. 64-bit length unmasked binary frame (70,000 bytes)
		sPong := buildRawWSFrame(true, 0, marasiws.OpPong, false, [4]byte{}, 0, nil)
		sFrame16 := buildRawWSFrame(true, 0, marasiws.OpBinary, false, [4]byte{}, 126, bytes.Repeat([]byte("c"), 300))
		sFrame64 := buildRawWSFrame(true, 0, marasiws.OpBinary, false, [4]byte{}, 127, bytes.Repeat([]byte("d"), 70000))
		var wantClient []byte
		wantClient = append(wantClient, sPong...)
		wantClient = append(wantClient, sFrame16...)
		wantClient = append(wantClient, sFrame64...)

		upstreamRead := make(chan []byte, 1)
		go func() {
			upstreamRead <- readAllWithDeadline(t, originPeer)
		}()
		clientRead := make(chan []byte, 1)
		go func() {
			clientRead <- readAllWithDeadline(t, clientPeer)
		}()

		// Write headers 1 byte at a time to exercise split-read header parsing.
		writeSplitHeader := func(w io.Writer, frame []byte, headerLen int) {
			t.Helper()
			for i := 0; i < headerLen; i++ {
				if _, err := w.Write(frame[i : i+1]); err != nil {
					t.Fatalf("writing header byte %d: %v", i, err)
				}
			}
			if _, err := w.Write(frame[headerLen:]); err != nil {
				t.Fatalf("writing payload: %v", err)
			}
		}

		writeErr := make(chan struct{})
		go func() {
			defer close(writeErr)
			writeSplitHeader(clientPeer, cFrame1, 6)
			writeSplitHeader(clientPeer, cPing, 6)
			writeSplitHeader(clientPeer, cFrame2, 6)
			writeSplitHeader(clientPeer, cFrame16, 8)  // 2 + 2 + 4
			writeSplitHeader(clientPeer, cFrame64, 14) // 2 + 8 + 4
		}()
		writeSplitHeader(originPeer, sPong, 2)
		writeSplitHeader(originPeer, sFrame16, 4)  // 2 + 2
		writeSplitHeader(originPeer, sFrame64, 10) // 2 + 8
		<-writeErr

		// Wait until both peers have received the sent frames before starting close.
		// Because net.Pipe is synchronous, once the writes returned, the relay has
		// already written those bytes into the destination pipes; wait briefly for
		// the relay loops to settle back at frame boundaries.
		time.Sleep(20 * time.Millisecond)

		payload, err := marasiws.EncodeClosePayload(marasiws.CloseGoingAway, "listener stopped")
		if err != nil {
			t.Fatal(err)
		}
		relay.startClose(payload)

		gotUpstream := <-upstreamRead
		gotClient := <-clientRead
		<-relayDone

		if len(gotUpstream) < len(wantUpstream) || !bytes.Equal(gotUpstream[:len(wantUpstream)], wantUpstream) {
			t.Fatalf("relayed client->origin bytes differed (got %d bytes, want prefix %d bytes)", len(gotUpstream), len(wantUpstream))
		}
		assertSingleCloseFrame(t, gotUpstream[len(wantUpstream):], true, marasiws.CloseGoingAway, "listener stopped")

		if len(gotClient) < len(wantClient) || !bytes.Equal(gotClient[:len(wantClient)], wantClient) {
			t.Fatalf("relayed origin->client bytes differed (got %d bytes, want prefix %d bytes)", len(gotClient), len(wantClient))
		}
		assertSingleCloseFrame(t, gotClient[len(wantClient):], false, marasiws.CloseGoingAway, "listener stopped")
	})

	t.Run("should finish an in-progress large frame before writing the close frame", func(t *testing.T) {
		for name, fromClient := range map[string]bool{
			"client to origin": true,
			"origin to client": false,
		} {
			t.Run(name, func(t *testing.T) {
				clientPeer, proxyClient := net.Pipe()
				proxyUpstream, originPeer := net.Pipe()
				t.Cleanup(func() {
					_ = clientPeer.Close()
					_ = originPeer.Close()
				})

				relay := newOpaqueRelay(proxyClient, proxyUpstream, true)
				relay.closeTimeout = 2 * time.Second
				relayDone := make(chan error, 1)
				go func() {
					relayDone <- relay.runWebSocket()
				}()

				largePayload := bytes.Repeat([]byte("Z"), 128*1024)
				largeFrame := buildRawWSFrame(true, 0, marasiws.OpBinary, fromClient, [4]byte{1, 2, 3, 4}, 127, largePayload)
				splitAt := 40 * 1024

				sender, receiver := originPeer, clientPeer
				otherPeer := originPeer
				wantSenderSideCloseMasked := false
				wantOtherSideCloseMasked := true
				if fromClient {
					sender, receiver = clientPeer, originPeer
					otherPeer = clientPeer
					wantSenderSideCloseMasked = true
					wantOtherSideCloseMasked = false
				}

				firstChunkSeen := make(chan struct{})
				receiverDone := make(chan []byte, 1)
				go func() {
					_ = receiver.SetReadDeadline(time.Now().Add(5 * time.Second))
					var all bytes.Buffer
					buf := make([]byte, 16*1024)
					signaled := false
					for {
						n, err := receiver.Read(buf)
						if n > 0 {
							all.Write(buf[:n])
							if !signaled && all.Len() >= splitAt {
								signaled = true
								close(firstChunkSeen)
							}
						}
						if err != nil {
							break
						}
					}
					receiverDone <- all.Bytes()
				}()

				otherDone := make(chan []byte, 1)
				go func() {
					otherDone <- readAllWithDeadline(t, otherPeer)
				}()

				// Send first part of the large frame.
				if _, err := sender.Write(largeFrame[:splitAt]); err != nil {
					t.Fatalf("writing first part: %v", err)
				}
				<-firstChunkSeen

				// Trigger close right in the middle of the large frame.
				payload, err := marasiws.EncodeClosePayload(marasiws.CloseNormalClosure, "")
				if err != nil {
					t.Fatal(err)
				}
				relay.startClose(payload)
				time.Sleep(20 * time.Millisecond)

				// Finish sending the large frame.
				if _, err := sender.Write(largeFrame[splitAt:]); err != nil {
					t.Fatalf("writing remainder: %v", err)
				}

				gotReceiver := <-receiverDone
				gotOther := <-otherDone
				<-relayDone

				if len(gotReceiver) < len(largeFrame) || !bytes.Equal(gotReceiver[:len(largeFrame)], largeFrame) {
					t.Fatalf("receiver did not get complete unchanged large frame (got %d bytes, frame %d bytes)", len(gotReceiver), len(largeFrame))
				}
				assertSingleCloseFrame(t, gotReceiver[len(largeFrame):], wantSenderSideCloseMasked, marasiws.CloseNormalClosure, "")
				assertSingleCloseFrame(t, gotOther, wantOtherSideCloseMasked, marasiws.CloseNormalClosure, "")
			})
		}
	})

	t.Run("should bound waiting for a stalled frame and close without a close frame", func(t *testing.T) {
		for name, test := range map[string]struct {
			fromClient bool
			partial    []byte
		}{
			"client stalled mid-payload": {
				fromClient: true,
				partial:    buildRawWSFrame(true, 0, marasiws.OpBinary, true, [4]byte{1, 2, 3, 4}, 0, bytes.Repeat([]byte("x"), 50))[:20],
			},
			"origin stalled mid-payload": {
				fromClient: false,
				partial:    buildRawWSFrame(true, 0, marasiws.OpBinary, false, [4]byte{}, 0, bytes.Repeat([]byte("y"), 50))[:20],
			},
			"client stalled mid-header": {
				fromClient: true,
				partial:    []byte{0x82},
			},
		} {
			t.Run(name, func(t *testing.T) {
				clientPeer, proxyClient := net.Pipe()
				proxyUpstream, originPeer := net.Pipe()
				t.Cleanup(func() {
					_ = clientPeer.Close()
					_ = originPeer.Close()
				})

				relay := newOpaqueRelay(proxyClient, proxyUpstream, true)
				relay.closeTimeout = 80 * time.Millisecond
				relayDone := make(chan error, 1)
				go func() {
					relayDone <- relay.runWebSocket()
				}()

				sender, receiver := originPeer, clientPeer
				otherPeer := originPeer
				if test.fromClient {
					sender, receiver = clientPeer, originPeer
					otherPeer = clientPeer
				}

				partialSeen := make(chan struct{})
				receiverDone := make(chan []byte, 1)
				go func() {
					_ = receiver.SetReadDeadline(time.Now().Add(5 * time.Second))
					var all bytes.Buffer
					buf := make([]byte, 1024)
					signaled := false
					for {
						n, err := receiver.Read(buf)
						if n > 0 {
							all.Write(buf[:n])
							if !signaled && all.Len() >= len(test.partial) {
								signaled = true
								close(partialSeen)
							}
						}
						if err != nil {
							break
						}
					}
					receiverDone <- all.Bytes()
				}()
				otherDone := make(chan []byte, 1)
				go func() {
					otherDone <- readAllWithDeadline(t, otherPeer)
				}()

				if _, err := sender.Write(test.partial); err != nil {
					t.Fatalf("writing stalled partial frame: %v", err)
				}
				<-partialSeen

				payload, _ := marasiws.EncodeClosePayload(marasiws.CloseNormalClosure, "")
				start := time.Now()
				relay.startClose(payload)

				select {
				case <-relayDone:
				case <-time.After(2 * time.Second):
					t.Fatal("stalled frame hung the relay close")
				}
				if elapsed := time.Since(start); elapsed > time.Second {
					t.Fatalf("close took too long: %v", elapsed)
				}

				gotReceiver := <-receiverDone
				<-otherDone
				if !bytes.Equal(gotReceiver, test.partial) {
					t.Fatalf("\nwanted:\nonly partial bytes %x with no close frame\ngot:\n%x", test.partial, gotReceiver)
				}
			})
		}
	})

	t.Run("should not send a second close frame in a direction that already carried one", func(t *testing.T) {
		clientPeer, proxyClient := net.Pipe()
		proxyUpstream, originPeer := net.Pipe()
		t.Cleanup(func() {
			_ = clientPeer.Close()
			_ = originPeer.Close()
		})

		relay := newOpaqueRelay(proxyClient, proxyUpstream, true)
		relay.closeTimeout = time.Second
		relayDone := make(chan error, 1)
		go func() {
			relayDone <- relay.runWebSocket()
		}()

		clientClosePayload, _ := marasiws.EncodeClosePayload(marasiws.CloseNormalClosure, "client done")
		clientCloseRaw := buildRawWSFrame(true, 0, marasiws.OpClose, true, [4]byte{9, 8, 7, 6}, 0, clientClosePayload)

		closeReceived := make(chan struct{})
		originDone := make(chan []byte, 1)
		go func() {
			_ = originPeer.SetReadDeadline(time.Now().Add(5 * time.Second))
			var all bytes.Buffer
			buf := make([]byte, 1024)
			signaled := false
			for {
				n, err := originPeer.Read(buf)
				if n > 0 {
					all.Write(buf[:n])
					if !signaled && all.Len() >= len(clientCloseRaw) {
						signaled = true
						close(closeReceived)
					}
				}
				if err != nil {
					break
				}
			}
			originDone <- all.Bytes()
		}()
		clientDone := make(chan []byte, 1)
		go func() {
			clientDone <- readAllWithDeadline(t, clientPeer)
		}()

		if _, err := clientPeer.Write(clientCloseRaw); err != nil {
			t.Fatal(err)
		}
		<-closeReceived
		time.Sleep(20 * time.Millisecond)

		proxyClosePayload, _ := marasiws.EncodeClosePayload(marasiws.CloseGoingAway, "")
		relay.startClose(proxyClosePayload)

		gotOrigin := <-originDone
		gotClient := <-clientDone
		<-relayDone

		// Origin must see ONLY the client's original close frame, not a second one.
		if !bytes.Equal(gotOrigin, clientCloseRaw) {
			t.Fatalf("\nwanted:\nexact client close frame %x\ngot:\n%x", clientCloseRaw, gotOrigin)
		}
		// Client had not seen a close from the origin yet, so it gets the proxy's close frame.
		assertSingleCloseFrame(t, gotClient, false, marasiws.CloseGoingAway, "")
	})

	t.Run("should copy invalid frame bytes unchanged and close without a close frame", func(t *testing.T) {
		for name, raw := range map[string][]byte{
			"unmasked client text":     []byte("ping-oos"),
			"reserved opcode":          {0x83, 0x80, 1, 2, 3, 4},
			"fragmented control frame": {0x08, 0x80, 1, 2, 3, 4},
			"oversized control frame":  {0x89, 0xFE, 0x00, 0x7E, 1, 2, 3, 4},
			"64-bit length MSB set":    {0x82, 0xFF, 0x80, 0, 0, 0, 0, 0, 0, 1, 1, 2, 3, 4},
		} {
			t.Run(name, func(t *testing.T) {
				clientPeer, proxyClient := net.Pipe()
				proxyUpstream, originPeer := net.Pipe()
				t.Cleanup(func() {
					_ = clientPeer.Close()
					_ = originPeer.Close()
				})

				relay := newOpaqueRelay(proxyClient, proxyUpstream, true)
				relay.closeTimeout = time.Second
				relayDone := make(chan error, 1)
				go func() {
					relayDone <- relay.runWebSocket()
				}()

				seen := make(chan struct{})
				originDone := make(chan []byte, 1)
				go func() {
					_ = originPeer.SetReadDeadline(time.Now().Add(5 * time.Second))
					var all bytes.Buffer
					buf := make([]byte, 1024)
					signaled := false
					for {
						n, err := originPeer.Read(buf)
						if n > 0 {
							all.Write(buf[:n])
							if !signaled && all.Len() >= len(raw) {
								signaled = true
								close(seen)
							}
						}
						if err != nil {
							break
						}
					}
					originDone <- all.Bytes()
				}()
				clientDone := make(chan []byte, 1)
				go func() {
					clientDone <- readAllWithDeadline(t, clientPeer)
				}()

				if _, err := clientPeer.Write(raw); err != nil {
					t.Fatal(err)
				}
				<-seen
				time.Sleep(20 * time.Millisecond)

				payload, _ := marasiws.EncodeClosePayload(marasiws.CloseNormalClosure, "")
				relay.startClose(payload)

				gotOrigin := <-originDone
				gotClient := <-clientDone
				<-relayDone

				if !bytes.Equal(gotOrigin, raw) {
					t.Fatalf("\nwanted:\nexact bytes %x with no close frame\ngot:\n%x", raw, gotOrigin)
				}
				if len(gotClient) != 0 {
					t.Fatalf("\nwanted:\nno close frame on client\ngot:\n%x", gotClient)
				}
			})
		}
	})

	t.Run("should not send a second close frame to client when origin already sent one", func(t *testing.T) {
		clientPeer, proxyClient := net.Pipe()
		proxyUpstream, originPeer := net.Pipe()
		t.Cleanup(func() {
			_ = clientPeer.Close()
			_ = originPeer.Close()
		})

		relay := newOpaqueRelay(proxyClient, proxyUpstream, true)
		relay.closeTimeout = time.Second
		relayDone := make(chan error, 1)
		go func() {
			relayDone <- relay.runWebSocket()
		}()

		originClosePayload, _ := marasiws.EncodeClosePayload(marasiws.CloseNormalClosure, "origin done")
		originCloseRaw := buildRawWSFrame(true, 0, marasiws.OpClose, false, [4]byte{}, 0, originClosePayload)

		closeReceived := make(chan struct{})
		clientDone := make(chan []byte, 1)
		go func() {
			_ = clientPeer.SetReadDeadline(time.Now().Add(5 * time.Second))
			var all bytes.Buffer
			buf := make([]byte, 1024)
			signaled := false
			for {
				n, err := clientPeer.Read(buf)
				if n > 0 {
					all.Write(buf[:n])
					if !signaled && all.Len() >= len(originCloseRaw) {
						signaled = true
						close(closeReceived)
					}
				}
				if err != nil {
					break
				}
			}
			clientDone <- all.Bytes()
		}()
		originDone := make(chan []byte, 1)
		go func() {
			originDone <- readAllWithDeadline(t, originPeer)
		}()

		if _, err := originPeer.Write(originCloseRaw); err != nil {
			t.Fatal(err)
		}
		<-closeReceived
		time.Sleep(20 * time.Millisecond)

		proxyClosePayload, _ := marasiws.EncodeClosePayload(marasiws.CloseGoingAway, "")
		relay.startClose(proxyClosePayload)

		gotClient := <-clientDone
		gotOrigin := <-originDone
		<-relayDone

		if !bytes.Equal(gotClient, originCloseRaw) {
			t.Fatalf("\nwanted:\nexact origin close frame %x\ngot:\n%x", originCloseRaw, gotClient)
		}
		assertSingleCloseFrame(t, gotOrigin, true, marasiws.CloseGoingAway, "")
	})
}
