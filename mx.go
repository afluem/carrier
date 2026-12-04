package carrier

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/afluem/bounce"
)

// Resolver looks up mail hosts and addresses; *net.Resolver implements it.
type Resolver interface {
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// MailHosts returns the hosts that receive mail for domain, most
// preferred first and shuffled within one preference, or the domain
// itself when it has no MX but has an address (RFC 5321 section 5.1).
// Records a Resolver returns with an error are used, as net.Resolver
// returns the valid ones next to a malformed one; following a CNAME is
// the Resolver's. When no record holds a usable host name the list is
// empty, with no error.
//
// A null MX (RFC 7505) is a permanent *Error 556 5.1.10, and a domain
// that does not exist or has neither MX nor address a permanent *Error
// 550 5.1.2, both classified at RCPT; any other lookup failure is a
// temporary *Error.
func MailHosts(ctx context.Context, r Resolver, domain string) ([]string, error) {
	return mailHosts(ctx, r, domain, rand.Shuffle)
}

func mailHosts(ctx context.Context, r Resolver, domain string, shuffle func(n int, swap func(i, j int))) ([]string, error) {
	mxs, err := r.LookupMX(ctx, domain)
	var dnsErr *net.DNSError
	switch {
	case len(mxs) > 0 && !slices.ContainsFunc(mxs, func(mx *net.MX) bool { return mx.Host != "." && mx.Host != "" }):
		return nil, Refuse(bounce.StageRCPT, 556, "5.1.10 "+domain+" accepts no mail (null MX)")
	case len(mxs) > 0:
		slices.SortStableFunc(mxs, func(a, b *net.MX) int { return int(a.Pref) - int(b.Pref) })
		for i := 0; i < len(mxs); {
			j := i
			for j < len(mxs) && mxs[j].Pref == mxs[i].Pref {
				j++
			}
			shuffle(j-i, func(x, y int) { mxs[i+x], mxs[i+y] = mxs[i+y], mxs[i+x] })
			i = j
		}
		hosts := make([]string, 0, len(mxs))
		for _, mx := range mxs {
			if h := strings.TrimSuffix(mx.Host, "."); h != "" && !strings.HasPrefix(h, ".") && !strings.HasSuffix(h, ".") {
				hosts = append(hosts, h)
			}
		}
		return hosts, nil
	case err != nil && (!errors.As(err, &dnsErr) || !dnsErr.IsNotFound):
		return nil, lookupError("look up the MX of "+domain, err)
	}
	if _, err := r.LookupNetIP(ctx, "ip", domain); err != nil {
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return nil, Refuse(bounce.StageRCPT, 550, "5.1.2 "+domain+" has no MX and no address")
		}
		return nil, lookupError("look up "+domain, err)
	}
	return []string{domain}, nil
}

func lookupError(what string, err error) *Error {
	return &Error{Stage: bounce.StageConnect, Temporary: true, Err: fmt.Errorf("%s: %w", what, err)}
}
