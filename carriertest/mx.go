// Package carriertest is the harness the carrier tests run on, for a
// program that uses carrier to test its own behavior without real mail
// servers, DNS or time: a scripted SMTP server (MX), a Resolver from
// maps, a Clock it advances, a Recorder of transitions and a test
// Certificate. Names and addresses are the caller's; use reserved ones
// (example.com, 192.0.2.0/24).
package carriertest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/netip"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// MX is a scripted SMTP server. It listens on 127.0.0.1 and, through
// Dial, also serves in memory, so an Engine whose Dialer.DialContext is
// Dial opens no socket. Set its fields before the first connection.
type MX struct {
	// Greeting is the first reply; one that is not 220 ends the session.
	Greeting string
	// Extensions are the EHLO keywords; STARTTLS is added when TLS is set.
	Extensions []string
	TLS        *tls.Config
	// Reply, when set, answers a command line, or "." for the end of
	// data, in place of the default reply. "" keeps the default; "hang"
	// waits 5s and closes; "close" closes; "reset" sends 354 and resets
	// the connection; a 421 reply closes after it.
	Reply func(line string) string
	// BreakTLS answers STARTTLS and then closes; Drop closes after each
	// message accepted with the default reply, not one Reply answered.
	BreakTLS, Drop bool

	ln       net.Listener
	mu       sync.Mutex
	lines    []string
	messages []string
	conns    int
	active   int
	peak     int
}

// NewMX starts an MX with opts applied, closed when t ends.
func NewMX(t testing.TB, opts ...func(*MX)) *MX {
	t.Helper()
	m, err := StartMX(opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// StartMX starts an MX with opts applied, as NewMX does, for a program
// with no test at hand: an example, or a dry run of a sender against a
// scripted server. The caller closes it.
func StartMX(opts ...func(*MX)) (*MX, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	m := &MX{ln: ln, Greeting: "220 mx.example.com ESMTP", Extensions: []string{"PIPELINING", "8BITMIME"}}
	for _, o := range opts {
		o(m)
	}
	go m.serve()
	return m, nil
}

// Addr is the address MX listens on, 127.0.0.1.
func (m *MX) Addr() netip.Addr { return netip.MustParseAddr("127.0.0.1") }

// Port is the TCP port MX listens on, for Dialer.Port.
func (m *MX) Port() int { return m.ln.Addr().(*net.TCPAddr).Port }

// Close stops listening; sessions open go on.
func (m *MX) Close() error { return m.ln.Close() }

// Dial serves one session in memory, whatever the address, for
// Dialer.DialContext.
func (m *MX) Dial(ctx context.Context, _, _ string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	client, server := net.Pipe()
	m.mu.Lock()
	m.conns++
	m.mu.Unlock()
	go m.session(server)
	return client, nil
}

// Lines returns every command line received, in order.
func (m *MX) Lines() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.lines...)
}

// Count returns how many command lines start with verb.
func (m *MX) Count(verb string) int {
	n := 0
	for _, l := range m.Lines() {
		if strings.HasPrefix(l, verb) {
			n++
		}
	}
	return n
}

// Messages returns the body of each message received after DATA, in
// order, whatever the reply to it.
func (m *MX) Messages() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.messages...)
}

// Connections returns how many connections MX accepted.
func (m *MX) Connections() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conns
}

// Peak returns the most sessions open at once.
func (m *MX) Peak() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peak
}

func (m *MX) serve() {
	for {
		c, err := m.ln.Accept()
		if err != nil {
			return
		}
		m.mu.Lock()
		m.conns++
		m.mu.Unlock()
		go m.session(c)
	}
}

func (m *MX) session(c net.Conn) {
	m.mu.Lock()
	m.active++
	m.peak = max(m.peak, m.active)
	m.mu.Unlock()
	defer func() {
		_ = c.Close()
		m.mu.Lock()
		m.active--
		m.mu.Unlock()
	}()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	text := textproto.NewConn(c)
	say := func(s string) bool {
		if s == "hang" {
			time.Sleep(5 * time.Second)
			return false
		}
		if s == "close" {
			return false
		}
		if s == "reset" {
			_ = text.PrintfLine("354 End data with <CR><LF>.<CR><LF>")
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			return false
		}
		return text.PrintfLine("%s", s) == nil
	}
	if !say(m.Greeting) || !strings.HasPrefix(m.Greeting, "220") {
		return
	}
	for {
		line, err := text.ReadLine()
		if err != nil {
			return
		}
		m.mu.Lock()
		m.lines = append(m.lines, line)
		m.mu.Unlock()
		verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		if m.Reply != nil {
			if r := m.Reply(line); r != "" {
				if !say(r) {
					return
				}
				if strings.HasPrefix(r, "421") {
					return
				}
				continue
			}
		}
		switch verb {
		case "EHLO":
			lines := append([]string{"mx.example.com"}, m.Extensions...)
			if m.TLS != nil && !slices.Contains(m.Extensions, "STARTTLS") {
				lines = append(lines, "STARTTLS")
			}
			for i := range lines {
				sep := "-"
				if i == len(lines)-1 {
					sep = " "
				}
				lines[i] = "250" + sep + lines[i]
			}
			out := strings.Join(lines, "\r\n")
			say(out)
		case "HELO", "MAIL", "RCPT", "RSET", "NOOP":
			say("250 2.0.0 Ok")
		case "STARTTLS":
			say("220 2.0.0 Ready to start TLS")
			if m.BreakTLS {
				return
			}
			tc := tls.Server(c, m.TLS)
			if tc.Handshake() != nil {
				return
			}
			c = tc
			text = textproto.NewConn(tc)
		case "DATA":
			say("354 End data with <CR><LF>.<CR><LF>")
			body, err := text.ReadDotBytes()
			if err != nil {
				return
			}
			m.mu.Lock()
			m.messages = append(m.messages, string(body))
			n := len(m.messages)
			m.mu.Unlock()
			if m.Reply != nil {
				if r := m.Reply("."); r != "" {
					if !say(r) || strings.HasPrefix(r, "421") {
						return
					}
					continue
				}
			}
			say("250 2.0.0 Ok: queued as Q" + strconv.Itoa(n))
			if m.Drop {
				return
			}
		case "QUIT":
			say("221 2.0.0 Bye")
			return
		default:
			say("502 5.5.2 Error: command not recognized")
		}
	}
}

// Leaf is the server certificate Certificate issues, which its options
// change.
type Leaf struct {
	// NotAfter is when the leaf expires; it starts an hour from now.
	NotAfter time.Time
	// DNSNames and IPAddresses are the names the leaf holds; DNSNames
	// starts with the host.
	DNSNames    []string
	IPAddresses []netip.Addr
}

// Certificate returns a server configuration for host, with a leaf from a
// new test CA changed by opts, and the pool of that CA.
func Certificate(t testing.TB, host string, opts ...func(*Leaf)) (*tls.Config, *x509.CertPool) {
	t.Helper()
	l := Leaf{NotAfter: time.Now().Add(time.Hour), DNSNames: []string{host}}
	for _, o := range opts {
		o(&l)
	}
	ips := make([]net.IP, len(l.IPAddresses))
	for i, a := range l.IPAddresses {
		ips[i] = a.AsSlice()
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "carrier test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: host}, DNSNames: l.DNSNames, IPAddresses: ips,
		NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: l.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der, caDER}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}, pool
}
