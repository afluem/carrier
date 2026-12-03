package carrier_test

import (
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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMX is a scripted SMTP server on 127.0.0.1. reply, when set, answers
// a command line in place of the default reply; "" keeps the default, and
// "hang" never answers.
type fakeMX struct {
	t        *testing.T
	ln       net.Listener
	greeting string
	ext      []string
	tls      *tls.Config
	reply    func(line string) string
	// breakTLS answers STARTTLS and then closes the connection; drop
	// closes it after each accepted message.
	breakTLS bool
	drop     bool

	mu       sync.Mutex
	lines    []string
	messages []string
	conns    int
	active   int
	peak     int
}

func newFakeMX(t *testing.T, opts ...func(*fakeMX)) *fakeMX {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &fakeMX{t: t, ln: ln, greeting: "220 mx.example.com ESMTP", ext: []string{"PIPELINING", "8BITMIME"}}
	for _, o := range opts {
		o(m)
	}
	if m.tls != nil {
		m.ext = append(m.ext, "STARTTLS")
	}
	t.Cleanup(func() { _ = ln.Close() })
	go m.serve()
	return m
}

func (m *fakeMX) addr() netip.Addr { return netip.MustParseAddr("127.0.0.1") }

func (m *fakeMX) port() int { return m.ln.Addr().(*net.TCPAddr).Port }

func (m *fakeMX) got() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.lines...)
}

func (m *fakeMX) delivered() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.messages...)
}

func (m *fakeMX) connections() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conns
}

func (m *fakeMX) serve() {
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

func (m *fakeMX) maxActive() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peak
}

func (m *fakeMX) count(verb string) int {
	n := 0
	for _, l := range m.got() {
		if strings.HasPrefix(l, verb) {
			n++
		}
	}
	return n
}

func (m *fakeMX) session(c net.Conn) {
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
	if !say(m.greeting) || !strings.HasPrefix(m.greeting, "220") {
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
		if m.reply != nil {
			if r := m.reply(line); r != "" {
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
			lines := append([]string{"mx.example.com"}, m.ext...)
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
			if m.breakTLS {
				return
			}
			tc := tls.Server(c, m.tls)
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
			if m.reply != nil {
				if r := m.reply("."); r != "" {
					if !say(r) {
						return
					}
					continue
				}
			}
			say("250 2.0.0 Ok: queued as Q" + strconv.Itoa(n))
			if m.drop {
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

// certificate returns a server configuration with a certificate for host
// and the pool of the CA that issued it.
func certificate(t *testing.T, host string) (*tls.Config, *x509.CertPool) {
	t.Helper()
	return certificateUntil(t, host, time.Now().Add(time.Hour))
}

// certificateUntil is certificate with a leaf that expires at notAfter.
func certificateUntil(t *testing.T, host string, notAfter time.Time) (*tls.Config, *x509.CertPool) {
	t.Helper()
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
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: notAfter,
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
