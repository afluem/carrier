package carrier

import (
	"crypto/x509"
	"errors"
	"strings"
)

// PolicyType is the policy type of a TLS report (RFC 8460 section 4.4).
type PolicyType string

// Policy types a TLSPolicy has.
const (
	PolicyNone PolicyType = "no-policy-found"
	PolicySTS  PolicyType = "sts"
)

// TLSPolicy is a recipient domain's TLS policy, such as its MTA-STS
// policy (RFC 8461) in testing or enforce mode. A policy in mode none is
// no policy.
type TLSPolicy struct {
	Type PolicyType
	// ID identifies the policy in reports, such as the id of the
	// _mta-sts TXT record.
	ID string
	// Enforce delivers only to the hosts MX names, over TLS with a
	// certificate valid for the host; without it the policy is in testing
	// mode and only reported against.
	Enforce bool
	// MX are the policy's host patterns: a name, or "*." and a name that
	// matches one more label on the left.
	MX []string
}

// ErrPolicyHosts: the recipient domain's enforced TLS policy names none
// of its mail hosts.
var ErrPolicyHosts = errors.New("carrier: no mail host matches the enforced TLS policy")

func (p *TLSPolicy) enforced() bool { return p != nil && p.Enforce }

// Matches reports whether host is one of the policy's MX patterns,
// compared without ASCII case and a trailing dot; a non-ASCII byte
// matches only itself, as in DNS (RFC 4343). A "*" anywhere but in a
// leading "*." label, or a pattern with no name, matches nothing.
func (p *TLSPolicy) Matches(host string) bool {
	host = lowerASCII(strings.TrimSuffix(host, "."))
	for _, pattern := range p.MX {
		pattern = lowerASCII(pattern)
		if suffix, ok := strings.CutPrefix(pattern, "*."); ok {
			label, rest, found := strings.Cut(host, ".")
			if suffix = strings.TrimSuffix(suffix, "."); suffix != "" && !strings.Contains(suffix, "*") && found && label != "" && rest == suffix {
				return true
			}
			continue
		}
		if pattern = strings.TrimSuffix(pattern, "."); pattern != "" && !strings.Contains(pattern, "*") && host == pattern {
			return true
		}
	}
	return false
}

// TLSResult is what a session's TLS came to for a TLS report: success,
// which a report counts, or the result type of a failure (RFC 8460
// section 4.3).
type TLSResult string

// Results of a SessionLog. TLSUnreported is a session a report does not
// count: one whose setup failed for a reason other than STARTTLS or the
// handshake, before or after TLS started, one that ran in clear text by
// choice, or one that reused a connection already counted.
const (
	TLSUnreported              TLSResult = ""
	TLSSuccess                 TLSResult = "success"
	TLSStartTLSNotSupported    TLSResult = "starttls-not-supported"
	TLSCertificateHostMismatch TLSResult = "certificate-host-mismatch"
	TLSCertificateExpired      TLSResult = "certificate-expired"
	TLSCertificateNotTrusted   TLSResult = "certificate-not-trusted"
	TLSValidationFailure       TLSResult = "validation-failure"
)

// tlsResult is the result of a session to host that Dial opened as s or
// failed with err, in mode, under policy. Without a policy a session
// succeeds once TLS starts; under one the host must match it and present
// a certificate valid for its name.
func tlsResult(s *Session, err error, mode TLSMode, host string, policy *TLSPolicy, roots *x509.CertPool) TLSResult {
	switch {
	case errors.Is(err, ErrNoStartTLS):
		return TLSStartTLSNotSupported
	case errors.Is(err, ErrTLSHandshake):
		return certificateResult(err)
	case err != nil, mode == TLSOff:
		return TLSUnreported
	case s.TLS() == nil:
		return TLSStartTLSNotSupported
	case policy == nil:
		return TLSSuccess
	case !policy.Matches(host):
		return TLSValidationFailure
	}
	if err := Verify(*s.TLS(), host, roots); err != nil {
		return certificateResult(err)
	}
	return TLSSuccess
}

func certificateResult(err error) TLSResult {
	var host x509.HostnameError
	var invalid x509.CertificateInvalidError
	var unknown x509.UnknownAuthorityError
	switch {
	case errors.As(err, &host):
		return TLSCertificateHostMismatch
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return TLSCertificateExpired
	case errors.As(err, &unknown):
		return TLSCertificateNotTrusted
	}
	return TLSValidationFailure
}

// lowerASCII maps A-Z to a-z and leaves every other byte as it is.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
