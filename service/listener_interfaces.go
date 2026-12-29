package service

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
)

// AddressFamily is the IP version of an address on a network interface.
type AddressFamily string

const (
	AddressFamilyIPv4 AddressFamily = "ipv4"
	AddressFamilyIPv6 AddressFamily = "ipv6"
)

// ListenerInterface is one address on the instance machine that the proxy
// listener can bind.
type ListenerInterface struct {
	Address   string        `json:"address"`
	Family    AddressFamily `json:"family"`
	Interface string        `json:"interface"`
}

// hostInterface is one network interface, its flags and the addresses on it.
type hostInterface struct {
	name  string
	flags net.Flags
	addrs []net.Addr
}

// readHostInterfaces reads the network interfaces of the machine the instance
// runs on, which on a remote instance is not the client's machine.
func readHostInterfaces() ([]hostInterface, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("listing network interfaces: %w", err)
	}
	hosts := make([]hostInterface, 0, len(interfaces))
	for _, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			// One unreadable interface should not hide the addresses of the others.
			continue
		}
		hosts = append(hosts, hostInterface{name: iface.Name, flags: iface.Flags, addrs: addrs})
	}
	return hosts, nil
}

// listenerInterfaces lists the IP addresses on hosts, IPv4 first, then by
// interface name and address. Unless all is set it lists only the addresses
// a client can reach a listener on: those on an interface that is up, without
// link-local, multicast and unspecified addresses. A link-local address needs
// the client to name the zone, and on macOS every tunnel and AirDrop
// interface carries one, so listing them buries the usable addresses.
func listenerInterfaces(hosts []hostInterface, all bool) []ListenerInterface {
	type entry struct {
		addr  netip.Addr
		iface string
	}
	var entries []entry
	for _, host := range hosts {
		if !all && host.flags&net.FlagUp == 0 {
			continue
		}
		for _, addr := range host.addrs {
			var ip net.IP
			switch addr := addr.(type) {
			case *net.IPNet:
				ip = addr.IP
			case *net.IPAddr:
				ip = addr.IP
			}
			parsed, ok := netip.AddrFromSlice(ip)
			if !ok {
				continue
			}
			parsed = parsed.Unmap()
			if !all && !reachableListenerAddress(parsed) {
				continue
			}
			// A link-local address binds only with its zone.
			if parsed.Is6() && (parsed.IsLinkLocalUnicast() || parsed.IsLinkLocalMulticast()) {
				parsed = parsed.WithZone(host.name)
			}
			entries = append(entries, entry{addr: parsed, iface: host.name})
		}
	}
	slices.SortFunc(entries, func(a, b entry) int {
		if a.addr.Is4() != b.addr.Is4() {
			if a.addr.Is4() {
				return -1
			}
			return 1
		}
		if order := strings.Compare(a.iface, b.iface); order != 0 {
			return order
		}
		return a.addr.Compare(b.addr)
	})
	items := make([]ListenerInterface, 0, len(entries))
	for _, entry := range entries {
		family := AddressFamilyIPv6
		if entry.addr.Is4() {
			family = AddressFamilyIPv4
		}
		items = append(items, ListenerInterface{Address: entry.addr.String(), Family: family, Interface: entry.iface})
	}
	return items
}

// reachableListenerAddress reports whether a client can reach a listener on
// addr without naming a zone: loopback, private, shared and global unicast
// addresses are; link-local, multicast and unspecified addresses are not.
func reachableListenerAddress(addr netip.Addr) bool {
	return !addr.IsUnspecified() && !addr.IsMulticast() && !addr.IsLinkLocalUnicast()
}

// parseAllQuery reads the all query parameter of GET /listener/interfaces.
// Absent means false; otherwise it must parse as a bool.
func parseAllQuery(r *http.Request) (all, ok bool) {
	raw := r.URL.Query().Get("all")
	if raw == "" {
		return false, true
	}
	all, err := strconv.ParseBool(raw)
	return all, err == nil
}

// listenerInterfacesInput is the query of GET /listener/interfaces.
type listenerInterfacesInput struct {
	All bool `json:"all,omitempty" jsonschema:"true also lists link-local, multicast and unspecified addresses, and interfaces that are down"`
}

// listenerInterfaceList is the GET /listener/interfaces response.
type listenerInterfaceList struct {
	Items []ListenerInterface `json:"items"`
}

var _ = declareTool(routeTool[listenerInterfacesInput, listenerInterfaceList](toolSpec{
	name:   "listener_interfaces",
	route:  "GET /listener/interfaces",
	effect: toolReads,
	description: `List the IP addresses and network interfaces of the machine Marasi runs on, to choose the address of listener_start, listener_update or service_control_start, or to find its VPN or LAN IP. ` +
		`On a remote instance they are that machine's, not yours. 0.0.0.0, which binds every IPv4 interface, is not listed.`,
}))

func (s *Server) serveListenerInterfaces(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	all, ok := parseAllQuery(r)
	if !ok {
		writeListenerError(w, r, fmt.Errorf("%w: all must be a bool", errInvalidListenerRequest))
		return
	}
	hosts, err := s.interfaces()
	if err != nil {
		fmt.Fprintf(os.Stderr, "reading listener interfaces: %v\n", err)
		writeListenerError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, listenerInterfaceList{Items: listenerInterfaces(hosts, all)})
}
