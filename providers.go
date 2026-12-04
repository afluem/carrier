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
	// Reference says where the ceilings come from: a URL of the
	// provider's documentation, or "practice" for values other MTAs ship.
	Reference string
}

const (
	kumoShaping      = "practice: KumoMTA assets/policy-extras/shaping.toml (2026-02-06)"
	kumoCommunity    = "practice: KumoMTA assets/community/shaping.toml (2026-09-18)"
	orangePostmaster = "https://postmaster.orange.fr/"
)

// DefaultProviders returns the providers an Engine knows without
// Engine.Providers, a new copy on each call. The suffixes were checked
// against the MX records of the providers' domains on 2026-12-04; only
// Comcast and Orange publish their limits.
func DefaultProviders() []Provider {
	out := slices.Clone(defaultProviders)
	for i := range out {
		out[i].MXSuffixes = slices.Clone(out[i].MXSuffixes)
	}
	return out
}

var defaultProviders = []Provider{
	{Name: "google", MXSuffixes: []string{".google.com", ".googlemail.com", ".smtp.goog"}, Connections: 5, MessagesPerSession: 50, Reference: kumoShaping},
	{Name: "yahoo", MXSuffixes: []string{".yahoodns.net"}, Connections: 10, MessagesPerSession: 20, Reference: kumoShaping},
	{Name: "outlook", MXSuffixes: []string{".olc.protection.outlook.com"}, Connections: 5, MessagesPerSession: 50, Reference: kumoShaping},
	{Name: "microsoft365", MXSuffixes: []string{".mail.protection.outlook.com", ".mx.microsoft"}, Connections: 5, MessagesPerSession: 50, Reference: kumoShaping},
	{Name: "icloud", MXSuffixes: []string{".icloud.com"}, Connections: 10, MessagesPerSession: 5, Reference: kumoShaping},
	{Name: "comcast", MXSuffixes: []string{".comcast.net"}, Connections: 25, MessagesPerSession: 1000, Reference: "https://www.xfinity.com/support/articles/email-errors"},
	{Name: "gmx", MXSuffixes: []string{".gmx.net", ".web.de"}, Connections: 4, MessagesPerSession: 20, Reference: kumoCommunity},
	{Name: "orange", MXSuffixes: []string{".orange.fr"}, Connections: 2, MessagesPerSession: 100, Reference: orangePostmaster},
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

func (e *Engine) ceiling(key poolKey) int {
	if e.Connections != nil {
		if n := e.Connections(key.source, key.provider); n > 0 {
			return n
		}
	}
	if p, ok := e.known(key.provider); ok && p.Connections > 0 {
		return p.Connections
	}
	return DefaultConnections
}

func (e *Engine) rateCeiling(key poolKey) float64 {
	if e.Rate != nil {
		if r := e.Rate(key.source, key.provider); r > 0 {
			return r
		}
	}
	if p, ok := e.known(key.provider); ok {
		return max(0, p.Rate)
	}
	return 0
}

func (e *Engine) providers() []Provider {
	if e.Providers == nil {
		return defaultProviders
	}
	return e.Providers
}

// known returns the provider named name.
func (e *Engine) known(name string) (Provider, bool) {
	i := slices.IndexFunc(e.providers(), func(p Provider) bool { return p.Name == name })
	if i < 0 {
		return Provider{}, false
	}
	return e.providers()[i], true
}

func (e *Engine) provider(domain string, hosts []string) string {
	if e.Provider != nil {
		if name := e.Provider(domain, hosts); name != "" {
			return name
		}
	}
	if p, ok := ProviderOf(e.providers(), hosts); ok {
		return p.Name
	}
	return Site(hosts)
}

func (e *Engine) messagesPerSession(key poolKey) int {
	if e.MessagesPerSession != nil {
		if n := e.MessagesPerSession(key.source, key.provider); n > 0 {
			return n
		}
	}
	if p, ok := e.known(key.provider); ok && p.MessagesPerSession > 0 {
		return p.MessagesPerSession
	}
	return DefaultMessagesPerSession
}
