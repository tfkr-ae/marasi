package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ErrLaunchConnectionNotFound means no open or recently closed launch
// connection has the requested id.
var ErrLaunchConnectionNotFound = errors.New("launch connection not found")

// ErrLaunchConnectionClosed means the launch connection is already closed.
var ErrLaunchConnectionClosed = errors.New("launch connection closed")

// ErrLaunchConnectionBusy means another launch is already in flight on the
// launch connection.
var ErrLaunchConnectionBusy = errors.New("launch connection busy")

// ErrLaunchConnectionProtocolMismatch means the launch mode or wire protocol
// does not match the launch connection's protocol.
var ErrLaunchConnectionProtocolMismatch = errors.New("launch connection protocol mismatch")

// ErrInvalidLaunchConnection means the launch connection request carries an
// invalid target, protocol, or option.
var ErrInvalidLaunchConnection = errors.New("invalid launch connection")

// LaunchConnectionState identifies whether a launch connection is open or closed.
type LaunchConnectionState string

const (
	// LaunchConnectionOpen indicates the underlying origin connection is open.
	LaunchConnectionOpen LaunchConnectionState = "open"
	// LaunchConnectionClosed indicates the underlying origin connection has closed.
	LaunchConnectionClosed LaunchConnectionState = "closed"
)

// LaunchConnectionCloseReason explains why a launch connection transitioned to closed.
type LaunchConnectionCloseReason string

const (
	// LaunchConnectionReasonUser means the caller closed the connection explicitly.
	LaunchConnectionReasonUser LaunchConnectionCloseReason = "user"
	// LaunchConnectionReasonOriginClosed means the origin closed the socket or
	// ended the connection (EOF, Connection: close, reset, or GOAWAY), or
	// switched protocols, as to a WebSocket, which keeps the socket open.
	LaunchConnectionReasonOriginClosed LaunchConnectionCloseReason = "origin_closed"
	// LaunchConnectionReasonRouteSwapped means the upstream proxy route changed.
	LaunchConnectionReasonRouteSwapped LaunchConnectionCloseReason = "route_swapped"
	// LaunchConnectionReasonCancelled means an in-flight launch on this connection was cancelled.
	LaunchConnectionReasonCancelled LaunchConnectionCloseReason = "cancelled"
	// LaunchConnectionReasonInterrupted means a project switch or service stop closed the connection.
	LaunchConnectionReasonInterrupted LaunchConnectionCloseReason = "interrupted"
)

// LaunchConnectionProtocol identifies the transport protocol negotiated when
// opening a launch connection.
type LaunchConnectionProtocol string

const (
	// LaunchConnectionProtocolDefault opens a raw TCP or TLS socket usable by
	// raw launches and normal HTTP/1.1 launches.
	LaunchConnectionProtocolDefault LaunchConnectionProtocol = ""
	// LaunchConnectionProtocolH2 negotiates HTTP/2 at open time for sequential
	// normal HTTP/2 launches.
	LaunchConnectionProtocolH2 LaunchConnectionProtocol = "h2"
)

// LaunchConnectionOptions configures opening a new launch connection.
type LaunchConnectionOptions struct {
	Target   LaunchTarget
	Name     string
	Protocol LaunchConnectionProtocol
}

// Normalize validates o and normalizes its target.
func (o LaunchConnectionOptions) Normalize() (LaunchConnectionOptions, error) {
	target, err := o.Target.Normalize()
	if err != nil {
		return LaunchConnectionOptions{}, err
	}
	switch o.Protocol {
	case LaunchConnectionProtocolDefault, LaunchConnectionProtocolH2:
	default:
		return LaunchConnectionOptions{}, fmt.Errorf("%w: unsupported protocol %q", ErrInvalidLaunchConnection, o.Protocol)
	}
	if o.Protocol != LaunchConnectionProtocolDefault && target.ALPN != nil {
		return LaunchConnectionOptions{}, fmt.Errorf("%w: alpn cannot be combined with protocol %q, which chooses its own", ErrInvalidLaunchConnection, o.Protocol)
	}
	return LaunchConnectionOptions{
		Target:   target,
		Name:     o.Name,
		Protocol: o.Protocol,
	}, nil
}

// LaunchConnection is an explicit, in-memory live origin connection owned by
// the service instance for the open project, global across launchpads.
type LaunchConnection struct {
	ID       uuid.UUID                `json:"id"`
	Name     string                   `json:"name"`
	Target   LaunchTarget             `json:"target"`
	Protocol LaunchConnectionProtocol `json:"protocol,omitempty"`
	// NegotiatedALPN is the protocol the origin chose from Target.ALPN, empty
	// when it chose none, and nil when the connection was opened without a list.
	NegotiatedALPN *string                     `json:"negotiated_alpn,omitempty"`
	State          LaunchConnectionState       `json:"state"`
	Reason         LaunchConnectionCloseReason `json:"reason,omitempty"`
	OpenedAt       time.Time                   `json:"opened_at"`
	ClosedAt       *time.Time                  `json:"closed_at,omitempty"`
}
