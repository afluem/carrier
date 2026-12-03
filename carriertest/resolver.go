package carriertest

import (
	"context"
	"net"
	"net/netip"
)

// Resolver is a carrier.Resolver from maps: MX by domain, IP by host
// name without the trailing dot. A name it lacks is not found; MXErr
// and IPErr, when set, fail every lookup.
type Resolver struct {
	MX    map[string][]*net.MX
	MXErr error
	IP    map[string][]netip.Addr
	IPErr error
}

// NotFound is the error of a name that does not exist.
func NotFound(name string) error {
	return &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

// LookupMX returns a copy of the MX records of name.
func (r Resolver) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	if r.MXErr != nil {
		return nil, r.MXErr
	}
	mxs, ok := r.MX[name]
	if !ok {
		return nil, NotFound(name)
	}
	out := make([]*net.MX, len(mxs))
	for i, m := range mxs {
		out[i] = &net.MX{Host: m.Host, Pref: m.Pref}
	}
	return out, nil
}

// LookupNetIP returns the addresses of host in network ("ip", "ip4" or
// "ip6").
func (r Resolver) LookupNetIP(_ context.Context, network, host string) ([]netip.Addr, error) {
	if r.IPErr != nil {
		return nil, r.IPErr
	}
	var addrs []netip.Addr
	for _, a := range r.IP[host] {
		if network == "ip" || (network == "ip4") == a.Is4() {
			addrs = append(addrs, a)
		}
	}
	if len(addrs) == 0 {
		return nil, NotFound(host)
	}
	return addrs, nil
}

// AnyDestination allows every address, for an Engine.Destination that
// must reach MX on 127.0.0.1 or a documentation address.
func AnyDestination(netip.Addr) bool { return true }
