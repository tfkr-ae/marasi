package domain

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ErrLaunchNotFound means no launch has the requested id.
var ErrLaunchNotFound = errors.New("launch not found")

// ErrLaunchFinished means the launch has already reached a terminal state.
var ErrLaunchFinished = errors.New("launch finished")

// ErrInvalidLaunchTarget means a launch target has an empty or malformed host,
// a port outside 1–65535, or an invalid SNI.
var ErrInvalidLaunchTarget = errors.New("invalid launch target")

// ErrLaunchPending means an operation was refused because it would remove a
// pending launch's pair from its launchpad, delete that pair, or delete the
// launchpad a pending launch was sent from (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md). It changes nothing;
// the client retries once the launch is completed, cancelled or failed.
var ErrLaunchPending = errors.New("launch pending")

// LaunchPendingError is the ErrLaunchPending a refused operation returns.
// IDs are the pending launches' ids, which are their pairs' UUIDs, in the
// order the registry sorts them: oldest first.
type LaunchPendingError struct {
	IDs []uuid.UUID
}

func (e *LaunchPendingError) Error() string {
	ids := make([]string, len(e.IDs))
	for i, id := range e.IDs {
		ids[i] = id.String()
	}
	return fmt.Sprintf("%v: %s", ErrLaunchPending, strings.Join(ids, ", "))
}

func (e *LaunchPendingError) Unwrap() error { return ErrLaunchPending }

// LaunchStatus identifies the lifecycle state of a launch.
type LaunchStatus string

const (
	// LaunchPending indicates that the launch has not reached a terminal state.
	LaunchPending LaunchStatus = "pending"
	// LaunchCompleted indicates that the response was received and drained,
	// or that the WebSocket handshake finished.
	LaunchCompleted LaunchStatus = "completed"
	// LaunchCancelled indicates that the launch was cancelled while pending.
	LaunchCancelled LaunchStatus = "cancelled"
	// LaunchFailed indicates that the launch ended without completing. Reason says why.
	LaunchFailed LaunchStatus = "failed"
)

// LaunchReason says why a launch failed.
type LaunchReason string

const (
	// LaunchReasonDuplicateID means the launch's pair could not be stored
	// because a pair with the same UUID already exists.
	LaunchReasonDuplicateID LaunchReason = "duplicate_id"
	// LaunchReasonUpstreamError means the proxy could not complete the round trip to the upstream.
	LaunchReasonUpstreamError LaunchReason = "upstream_error"
	// LaunchReasonNetworkError means the launch could not be sent through the proxy.
	LaunchReasonNetworkError LaunchReason = "network_error"
	// LaunchReasonDropped means an extension or a Checkpoint drop stopped the launch in the proxy.
	LaunchReasonDropped LaunchReason = "dropped"
	// LaunchReasonInterrupted means a project switch or service stop ended the launch.
	LaunchReasonInterrupted LaunchReason = "interrupted"
)

// Launch is a raw request sent from a launchpad through the proxy.
// Its ID is the UUID of the request/response pair it creates.
type Launch struct {
	ID          uuid.UUID    // Launch id, equal to the pair's UUID.
	LaunchpadID uuid.UUID    // Launchpad the launch belongs to.
	Status      LaunchStatus // Lifecycle state.
	Reason      LaunchReason // Why a failed launch failed. Empty otherwise.
}

// LaunchMode identifies how a launch is sent.
type LaunchMode string

const (
	// LaunchModeNormal sends an HTTP request through the proxy pipeline.
	LaunchModeNormal LaunchMode = "normal"
	// LaunchModeRaw sends exact unparsed bytes directly through the origin dialer.
	LaunchModeRaw LaunchMode = "raw"
)

// LaunchTarget identifies an explicit origin destination independently of the
// Host or :authority header in the request payload.
type LaunchTarget struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	TLS  bool   `json:"tls"`
	SNI  string `json:"sni,omitempty"`
}

// Normalize validates t and fills in the default port (443 for TLS, 80 for
// plain) when Port is 0.
func (t LaunchTarget) Normalize() (LaunchTarget, error) {
	if hasControlOrSpace(t.Host) {
		return LaunchTarget{}, fmt.Errorf("%w: invalid host %q", ErrInvalidLaunchTarget, t.Host)
	}
	host := t.Host
	if host == "" {
		return LaunchTarget{}, fmt.Errorf("%w: host is required", ErrInvalidLaunchTarget)
	}
	if strings.ContainsAny(host, "/\\") {
		return LaunchTarget{}, fmt.Errorf("%w: invalid host %q", ErrInvalidLaunchTarget, t.Host)
	}
	if strings.HasPrefix(host, "[") || strings.HasSuffix(host, "]") {
		if !strings.HasPrefix(host, "[") || !strings.HasSuffix(host, "]") {
			return LaunchTarget{}, fmt.Errorf("%w: invalid host %q", ErrInvalidLaunchTarget, t.Host)
		}
		unbracketed := host[1 : len(host)-1]
		if net.ParseIP(unbracketed) == nil {
			return LaunchTarget{}, fmt.Errorf("%w: invalid host %q", ErrInvalidLaunchTarget, t.Host)
		}
		host = unbracketed
	} else if strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return LaunchTarget{}, fmt.Errorf("%w: invalid host %q", ErrInvalidLaunchTarget, t.Host)
	}

	port := t.Port
	if port == 0 {
		if t.TLS {
			port = 443
		} else {
			port = 80
		}
	}
	if port < 1 || port > 65535 {
		return LaunchTarget{}, fmt.Errorf("%w: port %d out of range", ErrInvalidLaunchTarget, t.Port)
	}

	if hasControlOrSpace(t.SNI) {
		return LaunchTarget{}, fmt.Errorf("%w: invalid sni %q", ErrInvalidLaunchTarget, t.SNI)
	}
	sni := t.SNI
	if sni != "" && !t.TLS {
		return LaunchTarget{}, fmt.Errorf("%w: sni requires tls", ErrInvalidLaunchTarget)
	}

	return LaunchTarget{
		Host: host,
		Port: port,
		TLS:  t.TLS,
		SNI:  sni,
	}, nil
}

// HostPort returns the normalized host:port authority string.
func (t LaunchTarget) HostPort() string {
	return net.JoinHostPort(t.Host, strconv.Itoa(t.Port))
}

// Scheme returns "https" when TLS is true and "http" otherwise.
func (t LaunchTarget) Scheme() string {
	if t.TLS {
		return "https"
	}
	return "http"
}

// Metadata returns the JSON-ready metadata map stored under metadata.target.
func (t LaunchTarget) Metadata() map[string]any {
	m := map[string]any{
		"host": t.Host,
		"port": t.Port,
		"tls":  t.TLS,
	}
	if t.SNI != "" {
		m["sni"] = t.SNI
	}
	return m
}

func hasControlOrSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// LaunchOptions configures a launch from a launchpad.
type LaunchOptions struct {
	Raw          []byte
	LaunchpadID  uuid.UUID
	Mode         LaunchMode
	UseHTTPS     bool
	Target       *LaunchTarget
	ConnectionID *uuid.UUID
	ReadTimeout  *time.Duration
}
