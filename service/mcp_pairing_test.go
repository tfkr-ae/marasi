package service

import (
	"bytes"
	"encoding/json"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi"
	"rsc.io/qr/coding"
)

func TestMCPPairing(t *testing.T) {
	t.Parallel()

	const password = "p&ss <word>"
	tools, err := builtMCPTools()
	if err != nil {
		t.Fatal(err)
	}
	// connect serves an instance guarded by password and returns a client on
	// its socket, one on its network address, and that address.
	connect := func(t *testing.T, password string) (server *Server, socket, network *mcpTestClient, address string) {
		t.Helper()
		server = newTestServer(&marasi.Proxy{}, func() {})
		address = startMCPNetworkAddress(t, server, password)
		httpClient := http.DefaultClient
		if password != "" {
			httpClient = &http.Client{Transport: bearerTransport{password}}
		}
		socket = connectMCP(t, "http://marasi"+mcpPath, unixHTTPClient(t, startUnixControlServer(t, server)), mcpVersionStateless, tools)
		network = connectMCP(t, address+mcpPath, httpClient, mcpVersionHandshake, tools)
		return server, socket, network, address
	}
	server, socket, network, address := connect(t, password)
	_, openSocket, openNetwork, openAddress := connect(t, "")
	port := address[strings.LastIndex(address, ":")+1:]

	t.Run("should return the address, the password and the instance on the socket and the network", func(t *testing.T) {
		for name, client := range map[string]*mcpTestClient{"socket": socket, "network": network} {
			got := mcpCall[Pairing](t, client, "service_control_pair", nil)
			if want := (Pairing{URL: address, Password: password, Instance: server.instance}); got != want {
				t.Fatalf("\nwanted:\n%+v on the %s\ngot:\n%+v", want, name, got)
			}
		}
	})

	t.Run("should leave out the password when none is set", func(t *testing.T) {
		stray := connectMCP(t, openAddress+mcpPath, &http.Client{Transport: bearerTransport{"stray"}}, mcpVersionStateless, tools)
		for name, client := range map[string]*mcpTestClient{"socket": openSocket, "network": openNetwork, "network with a needless password": stray} {
			var got map[string]any
			if err := json.Unmarshal(client.call(t, "service_control_pair", nil), &got); err != nil {
				t.Fatal(err)
			}
			if _, has := got["password"]; has || got["url"] != openAddress {
				t.Fatalf("\nwanted:\n%s and no password on the %s\ngot:\n%v", openAddress, name, got)
			}
		}
	})

	t.Run("should replace the host and keep the port", func(t *testing.T) {
		for _, client := range []*mcpTestClient{socket, network} {
			for host, want := range map[string]string{
				"100.64.0.7":             "http://100.64.0.7:" + port,
				"fd7a:115c::7":           "http://[fd7a:115c::7]:" + port,
				"laptop.tail1234.ts.net": "http://laptop.tail1234.ts.net:" + port,
			} {
				if got := mcpCall[Pairing](t, client, "service_control_pair", map[string]any{"host": host}); got.URL != want || got.Password != password {
					t.Fatalf("\nwanted:\n%s with the password\ngot:\n%+v", want, got)
				}
			}
			client.refuse(t, "service_control_pair", map[string]any{"host": "100.64.0.7:80"}, "invalid_arguments")
		}
		for _, client := range []*mcpTestClient{openSocket, openNetwork} {
			if message := client.refuse(t, "service_control_pair", map[string]any{"host": "laptop.local"}, "password_required"); !strings.Contains(message, "IP address") {
				t.Fatalf("\nwanted:\na refusal that asks for an IP address\ngot:\n%s", message)
			}
			if got := mcpCall[Pairing](t, client, "service_control_pair", map[string]any{"host": "192.168.1.20"}); !strings.HasPrefix(got.URL, "http://192.168.1.20:") {
				t.Fatalf("\nwanted:\nthe IP address accepted\ngot:\n%+v", got)
			}
		}
	})

	t.Run("should replace the whole URL", func(t *testing.T) {
		for _, client := range []*mcpTestClient{socket, network} {
			if got := mcpCall[Pairing](t, client, "service_control_pair", map[string]any{"url": "https://marasi.example/work/"}); got.URL != "https://marasi.example/work" || got.Password != password {
				t.Fatalf("\nwanted:\nhttps://marasi.example/work with the password\ngot:\n%+v", got)
			}
			for _, arguments := range []map[string]any{
				{"url": "marasi.example"},
				{"url": "ftp://marasi.example"},
				{"url": "https://marasi.example?a=b"},
				{"url": "https://marasi.example", "host": "100.64.0.7"},
			} {
				client.refuse(t, "service_control_pair", arguments, "invalid_arguments")
			}
		}
	})

	t.Run("should use the Host the client reached the network address by", func(t *testing.T) {
		request := rawMCPCall(t, t.Context(), address+mcpPath, mcpVersionStateless, "service_control_pair", "{}")
		request.Header.Set("Authorization", "bearer "+password)
		request.Host = "marasi.example"
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if want := `"url":"http://marasi.example"`; err != nil || !strings.Contains(string(body), want) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s, %v", want, body, err)
		}
	})

	t.Run("should add a QR code that decodes to the payload", func(t *testing.T) {
		for _, client := range []*mcpTestClient{socket, network} {
			got := mcpCall[pairingResult](t, client, "service_control_pair", map[string]any{"qr": true, "host": "100.64.0.7"})
			if got.QR == nil || got.QR.MimeType != "image/png" || got.QR.Filename != "pairing.png" || got.QR.SizeBytes != int64(len(got.QR.Content)) {
				t.Fatalf("\nwanted:\npairing.png\ngot:\n%+v", got.QR)
			}
			var decoded Pairing
			if err := json.Unmarshal([]byte(decodeQRCode(t, got.QR.Content)), &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded != got.Pairing || decoded.Password != password || decoded.URL != "http://100.64.0.7:"+port {
				t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", got.Pairing, decoded)
			}
		}
	})

	t.Run("should save the QR code to a path, with or without qr", func(t *testing.T) {
		dir := t.TempDir()
		for name, arguments := range map[string]map[string]any{"a.png": {"qr": true}, "b.png": {}} {
			path := filepath.Join(dir, name)
			got := mcpCall[pairingResult](t, network, "service_control_pair", changed(arguments, "save_to", path))
			contents, err := os.ReadFile(path)
			if err != nil || got.QR == nil || got.QR.Path != path || got.QR.Content != nil {
				t.Fatalf("\nwanted:\nthe QR code at %s only\ngot:\n%+v, %v", path, got.QR, err)
			}
			if text := decodeQRCode(t, contents); !strings.Contains(text, address) {
				t.Fatalf("\nwanted:\na QR code of %s\ngot:\n%s", address, text)
			}
			network.refuse(t, "service_control_pair", map[string]any{"save_to": path}, "path_already_exists")
		}
		checkFolder(t, dir, "a.png", "b.png")
	})

	t.Run("should never give a network client a password it did not send", func(t *testing.T) {
		// The client connected while no password was set, or sent one that
		// was then replaced, so its request passed a check that no longer
		// holds. Only a race does this, so the state is set up by hand.
		server, _, _, _ := connect(t, "")
		for _, sent := range []string{"", "old password"} {
			request, err := http.NewRequest(http.MethodPost, address+mcpPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			if sent != "" {
				request.Header.Set("Authorization", "Bearer "+sent)
			}
			server.control.password.set("a secret set meanwhile")
			got, err := server.networkPairing(request)
			if err != nil || got.Password != sent {
				t.Fatalf("\nwanted:\nthe password sent, %q\ngot:\n%+v, %v", sent, got, err)
			}
		}
	})

	t.Run("should refuse on the socket while there is no network address", func(t *testing.T) {
		server := newTestServer(&marasi.Proxy{}, func() {})
		server.EnableControlAddress(password, nil, io.Discard)
		client := newMCPTestClient(t, server)
		if message := client.refuse(t, "service_control_pair", nil, "listener_inactive"); strings.Contains(message, password) {
			t.Fatalf("\nwanted:\nno password\ngot:\n%s", message)
		}
	})
}

// decodeQRCode reads the text of a QR code in one byte segment from its PNG,
// as a scanner would, with no error correction. rsc.io/qr only encodes, but
// its plan says what each module of a code holds.
func decodeQRCode(t *testing.T, contents []byte) string {
	t.Helper()
	image, err := png.Decode(bytes.NewReader(contents))
	if err != nil {
		t.Fatalf("decoding PNG: %v", err)
	}
	width := image.Bounds().Dx()
	dark := func(x, y int) bool { r, _, _, _ := image.At(x, y).RGBA(); return r < 0x8000 }
	border := 0
	for !dark(border, border) {
		border++
	}
	// The finder pattern in the corner is seven modules wide.
	finder := 0
	for dark(border+finder, border) {
		finder++
	}
	scale := finder / 7
	size := (width - 2*border) / scale
	module := func(x, y int) bool { return dark(border+x*scale+scale/2, border+y*scale+scale/2) }
	version := coding.Version((size - 17) / 4)
	// The first five format bits, left of the finder pattern's separator and
	// masked with 10101, are the level and the mask.
	format := 0
	for x := range 5 {
		format <<= 1
		if module(x, 8) {
			format |= 1
		}
	}
	format ^= 0b10101
	level := map[int]coding.Level{0b01: coding.L, 0b00: coding.M, 0b11: coding.Q, 0b10: coding.H}[format>>3]
	plan, err := coding.NewPlan(version, level, coding.Mask(format&0b111))
	if err != nil {
		t.Fatalf("planning QR code: %v", err)
	}
	data := make([]byte, plan.DataBytes)
	for y, row := range plan.Pixel {
		for x, pixel := range row {
			if pixel.Role() != coding.Data {
				continue
			}
			if module(x, y) != (pixel&coding.Invert != 0) {
				data[pixel.Offset()/8] |= 1 << (7 - pixel.Offset()%8)
			}
		}
	}
	bit := 0
	read := func(count int) int {
		value := 0
		for range count {
			value = value<<1 | int(data[bit/8]>>(7-bit%8)&1)
			bit++
		}
		return value
	}
	if mode := read(4); mode != 0b0100 {
		t.Fatalf("\nwanted:\na byte segment\ngot:\nmode %04b", mode)
	}
	lengthBits := 8
	if version >= 10 {
		lengthBits = 16
	}
	text := make([]byte, read(lengthBits))
	for i := range text {
		text[i] = byte(read(8))
	}
	return string(text)
}
