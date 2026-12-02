package carrier

import (
	"slices"
	"strings"
)

// Provider is a mailbox provider: the MX hosts that mark it and the
// ceilings of each path to it from one source address. Zero ceilings take
// the Engine's defaults.
type Provider struct {
	Name string
	// MXSuffixes match a destination when every one of its MX hosts ends
	// with one of them, such as ".google.com".
	MXSuffixes []string
	// Connections, MessagesPerSession and Rate (messages a second) are the
	// ceilings of a path to the provider from one source address.
	Connections        int
	MessagesPerSession int
	Rate               float64
	// Source says where the ceilings come from: a URL of the provider's
	// documentation, or "practice" for values other MTAs ship.
	Source string
}

const kumoShaping = "practice: KumoMTA assets/policy-extras/shaping.toml (2026-02-06)"

// DefaultProviders are the providers an Engine knows without
// Engine.Providers. The suffixes were checked against the MX records of
// the providers' domains on 2026-12-02; only Comcast publishes its
// limits.
var DefaultProviders = []Provider{
	{Name: "google", MXSuffixes: []string{".google.com", ".googlemail.com"}, Connections: 5, MessagesPerSession: 50, Source: kumoShaping},
	{Name: "yahoo", MXSuffixes: []string{".yahoodns.net"}, Connections: 10, MessagesPerSession: 20, Source: kumoShaping},
	{Name: "outlook", MXSuffixes: []string{".olc.protection.outlook.com"}, Connections: 5, MessagesPerSession: 50, Source: kumoShaping},
	{Name: "microsoft365", MXSuffixes: []string{".mail.protection.outlook.com", ".mx.microsoft"}, Connections: 5, MessagesPerSession: 50, Source: kumoShaping},
	{Name: "icloud", MXSuffixes: []string{".icloud.com"}, Connections: 10, MessagesPerSession: 5, Source: kumoShaping},
	{Name: "comcast", MXSuffixes: []string{".comcast.net"}, Connections: 25, MessagesPerSession: 1000, Source: "https://www.xfinity.com/support/articles/email-errors"},
	{Name: "gmx", MXSuffixes: []string{".gmx.net", ".web.de"}, Connections: 4, MessagesPerSession: 20, Source: kumoShaping},
	{Name: "orange", MXSuffixes: []string{".orange.fr"}, Connections: 2, MessagesPerSession: 100, Source: kumoShaping},
}

// ProviderOf returns the first provider whose MX suffixes match every
// host, compared without case and a trailing dot.
func ProviderOf(providers []Provider, hosts []string) (Provider, bool) {
	if len(hosts) == 0 {
		return Provider{}, false
	}
	for _, p := range providers {
		all := true
		for _, h := range hosts {
			h = strings.ToLower(strings.TrimSuffix(h, "."))
			if !slices.ContainsFunc(p.MXSuffixes, func(s string) bool { return strings.HasSuffix(h, strings.ToLower(s)) }) {
				all = false
				break
			}
		}
		if all {
			return p, true
		}
	}
	return Provider{}, false
}

// Site names a destination that no provider matches: its MX hosts in
// lower case, sorted and joined by commas, so domains hosted on the same
// servers share one path.
func Site(hosts []string) string {
	s := make([]string, len(hosts))
	for i, h := range hosts {
		s[i] = strings.ToLower(strings.TrimSuffix(h, "."))
	}
	slices.Sort(s)
	return strings.Join(slices.Compact(s), ",")
}
