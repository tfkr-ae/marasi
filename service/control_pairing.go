package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"rsc.io/qr"
)

// Pairing is what a client needs to connect to the control listener's
// network address: its URL, the control password when one is set, and the
// instance's name. A QR code of it is how Pairing hands it to another device.
type Pairing struct {
	URL      string `json:"url"`
	Password string `json:"password,omitempty"`
	Instance string `json:"instance"`
}

var (
	// ErrInvalidPairingHost refuses a pairing host that is not a hostname or
	// an IP address alone.
	ErrInvalidPairingHost = errors.New("want a hostname or IP address without a port")
	// ErrPairingHostNeedsPassword refuses a pairing host that is a hostname
	// on an instance with no control password. Its network address refuses a
	// Host that is a hostname, so the URL could never connect.
	ErrPairingHostNeedsPassword = errors.New("the instance has no control password, so its network address accepts only an IP address as the host")
)

// WithHost returns p with the host of its URL replaced by host and the port
// kept.
func (p Pairing) WithHost(host string) (Pairing, error) {
	isIP := net.ParseIP(host) != nil
	if !isIP && (strings.ContainsAny(host, ":/?#@[]% \t") || strings.TrimSpace(host) == "") {
		return Pairing{}, ErrInvalidPairingHost
	}
	if !isIP && p.Password == "" {
		return Pairing{}, ErrPairingHostNeedsPassword
	}
	parsed, err := url.Parse(p.URL)
	if err != nil {
		return Pairing{}, fmt.Errorf("parsing pairing URL: %w", err)
	}
	if port := parsed.Port(); port != "" {
		parsed.Host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		parsed.Host = "[" + host + "]"
	} else {
		parsed.Host = host
	}
	p.URL = parsed.String()
	return p, nil
}

// QRCode returns the QR code of p's JSON, which another device scans.
func (p Pairing) QRCode() (*qr.Code, error) {
	payload, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("encoding pairing payload: %w", err)
	}
	code, err := qr.Encode(string(payload), qr.M)
	if err != nil {
		return nil, fmt.Errorf("encoding pairing QR code: %w", err)
	}
	return code, nil
}

// pairingInput is what service_control_pair changes about the payload.
type pairingInput struct {
	Host string `json:"host,omitempty" in:"tool" jsonschema:"hostname or IP address, without a port, to put in the URL instead of the instance's own, such as a VPN IP; the port is kept. A hostname needs a control password"`
	URL  string `json:"url,omitempty" in:"tool" jsonschema:"http or https URL to use instead of the whole address, for a TLS reverse proxy in front of the instance. Cannot be combined with host"`
	QR   bool   `json:"qr,omitempty" in:"tool" jsonschema:"true adds the payload as a QR code, a PNG in base64"`
	saveToInput
}

// pairingResult is the Pairing payload with its QR code when asked for.
type pairingResult struct {
	Pairing
	QR *fileContent `json:"qr,omitempty"`
}

var _ = declareTool(customTool(toolSpec{
	name:           "service_control_pair",
	route:          "GET /service/control-listener/pairing",
	effect:         toolChanges,
	noProjectToken: "changes nothing but a new file at save_to",
	description: `Pair another device, such as a phone, with this Marasi instance: returns the control listener's network address, the control password when one is set, and the instance name, and with qr a QR code of them to scan. ` +
		`Use it only when the user asks to pair a device, because the result shows the password, and the QR code holds it too. ` +
		`The instance needs a network address (service_control_start), and the device must be able to reach it at the URL: an address on 127.0.0.1 works only on the instance machine, whatever host you give. ` +
		`save_to writes the QR code to a file instead, with or without qr.`,
}, pairDevice))

func pairDevice(ctx context.Context, call *toolCall, input pairingInput) (pairingResult, error) {
	if input.Host != "" && input.URL != "" {
		return pairingResult{}, refuseTool("invalid_arguments", "give host or url, not both: url replaces the host too")
	}
	pairing, err := call.pairing(ctx)
	if err != nil {
		return pairingResult{}, err
	}
	switch {
	case input.URL != "":
		endpoint, err := RemoteEndpoint(input.URL, "")
		if err != nil {
			return pairingResult{}, refuseTool("invalid_arguments", err.Error())
		}
		pairing.URL = endpoint.String()
	case input.Host != "":
		pairing, err = pairing.WithHost(input.Host)
		switch {
		case errors.Is(err, ErrPairingHostNeedsPassword):
			return pairingResult{}, refuseTool("password_required", err.Error()+"; give an IP address, or set a control password with service_control_update")
		case errors.Is(err, ErrInvalidPairingHost):
			return pairingResult{}, refuseTool("invalid_arguments", fmt.Sprintf("host %q: %v", input.Host, err))
		case err != nil:
			return pairingResult{}, err
		}
	}
	result := pairingResult{Pairing: pairing}
	if input.QR || input.SaveTo != "" {
		code, err := pairing.QRCode()
		if err != nil {
			return pairingResult{}, err
		}
		file, err := fileResult(input.SaveTo, "pairing.png", "image/png", code.PNG())
		if err != nil {
			return pairingResult{}, err
		}
		result.QR = &file
	}
	return result, nil
}

// pairing reads the Pairing payload as the call's client may have it: from
// the route on the socket, and from the client's own request on the network
// address, where the route refuses.
func (c *toolCall) pairing(ctx context.Context) (Pairing, error) {
	if _, onNetwork := ctx.Value(networkConnKey{}).(*networkConn); onNetwork {
		return c.server.networkPairing(c.exchange.request)
	}
	request, err := c.request()
	if err != nil {
		return Pairing{}, err
	}
	response, err := c.send(ctx, request)
	if err != nil {
		return Pairing{}, err
	}
	var pairing Pairing
	if err := json.Unmarshal(response.body.Bytes(), &pairing); err != nil {
		return Pairing{}, fmt.Errorf("decoding pairing payload: %w", err)
	}
	return pairing, nil
}

// networkPairing builds the Pairing payload for the client that sent r to
// the network address, from the address and the password it used. The
// instance's own password never goes into it, so a client whose password was
// replaced after its request passed the check does not learn the new one.
func (s *Server) networkPairing(r *http.Request) (Pairing, error) {
	endpoint, err := RemoteEndpoint("http://"+r.Host, "")
	if err != nil {
		return Pairing{}, refuseTool("invalid_host", "the request's Host header does not name an address; give url")
	}
	pairing := Pairing{URL: endpoint.String(), Instance: s.instance}
	if s.control.password.IsSet() {
		pairing.Password, _ = bearerToken(r.Header.Get("Authorization"))
	}
	return pairing, nil
}

// Addresses that only the default route reaches, one per address family.
// Connecting a UDP socket to one picks the interface without sending a
// packet. They are documentation addresses, so nothing would answer if a
// packet were sent.
const (
	defaultRouteProbeIPv4 = "192.0.2.1:9"
	defaultRouteProbeIPv6 = "[2001:db8::1]:9"
)

// servePairing answers with the Pairing payload, only on the socket: the
// password it carries must never reach a client that does not already
// hold it, and only someone on the instance machine with socket access may
// read it from the instance.
func (s *Server) servePairing(w http.ResponseWriter, r *http.Request) {
	if _, onNetwork := r.Context().Value(networkConnKey{}).(*networkConn); onNetwork {
		writeRefusal(w, r, http.StatusForbidden, "socket_only", "pairing is available only through the socket")
		return
	}
	status := s.control.Status()
	if status.ControlListener == nil {
		writeRefusal(w, r, http.StatusConflict, "listener_inactive", "the control listener has no network address running")
		return
	}
	host, port, err := net.SplitHostPort(*status.ControlListener)
	if err != nil {
		writeListenerError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, Pairing{
		URL:      (&url.URL{Scheme: "http", Host: net.JoinHostPort(reachableHost(host), port)}).String(),
		Password: s.control.Password(),
		Instance: s.instance,
	})
}

// reachableHost is the host another device should use for a network
// address bound on host. A wildcard address is replaced with the IP of the
// interface on the default route, or loopback when there is no default
// route, since no device elsewhere can connect then anyway.
func reachableHost(host string) string {
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsUnspecified() {
		return host
	}
	network, probe, loopback := "udp6", defaultRouteProbeIPv6, net.IPv6loopback
	if ip.To4() != nil {
		network, probe, loopback = "udp4", defaultRouteProbeIPv4, net.IPv4(127, 0, 0, 1)
	}
	conn, err := net.Dial(network, probe)
	if err != nil {
		return loopback.String()
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}
