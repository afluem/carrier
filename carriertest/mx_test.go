package carriertest_test

import (
	"context"
	"crypto/x509"
	"net/netip"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/afluem/carrier/carriertest"
)

func dial(t *testing.T, mx *carriertest.MX) *textproto.Conn {
	t.Helper()
	c, err := mx.Dial(context.Background(), "tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	text := textproto.NewConn(c)
	t.Cleanup(func() { _ = text.Close() })
	if _, _, err := text.ReadResponse(220); err != nil {
		t.Fatal(err)
	}
	return text
}

func TestMXOffersStartTLSWhenTLSIsSetAfterNewMX(t *testing.T) {
	mx := carriertest.NewMX(t)
	mx.TLS, _ = carriertest.Certificate(t, "mx.example.com")
	text := dial(t, mx)
	if err := text.PrintfLine("EHLO client.example.org"); err != nil {
		t.Fatal(err)
	}
	_, msg, err := text.ReadResponse(250)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(msg, "STARTTLS"); n != 1 {
		t.Errorf("EHLO reply offers STARTTLS %d times, want once:\n%s", n, msg)
	}
}

func TestMXClosesAfterA421ToTheEndOfData(t *testing.T) {
	mx := carriertest.NewMX(t)
	mx.Reply = func(line string) string {
		if line == "." {
			return "421 4.7.0 Try again later"
		}
		return ""
	}
	text := dial(t, mx)
	for _, cmd := range []struct {
		line string
		code int
	}{{"EHLO client.example.org", 250}, {"MAIL FROM:<a@example.org>", 250}, {"RCPT TO:<b@example.com>", 250}, {"DATA", 354}} {
		if err := text.PrintfLine("%s", cmd.line); err != nil {
			t.Fatal(err)
		}
		if _, _, err := text.ReadResponse(cmd.code); err != nil {
			t.Fatalf("%s: %v", cmd.line, err)
		}
	}
	if err := text.PrintfLine("Subject: x\r\n\r\nx\r\n."); err != nil {
		t.Fatal(err)
	}
	if _, _, err := text.ReadResponse(421); err != nil {
		t.Fatal(err)
	}
	if err := text.PrintfLine("NOOP"); err == nil {
		if code, msg, err := text.ReadResponse(250); err == nil {
			t.Errorf("NOOP after a 421 got %d %s, want the connection closed", code, msg)
		}
	}
}

func TestCertificateOptions(t *testing.T) {
	notAfter := time.Now().Add(30 * time.Minute).Truncate(time.Second)
	cfg, roots := carriertest.Certificate(t, "mx.example.com", func(l *carriertest.Leaf) {
		l.NotAfter = notAfter
		l.DNSNames = append(l.DNSNames, "mx2.example.com")
		l.IPAddresses = []netip.Addr{netip.MustParseAddr("192.0.2.25")}
	})
	leaf, err := x509.ParseCertificate(cfg.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if !leaf.NotAfter.Equal(notAfter) {
		t.Errorf("NotAfter %s, want %s", leaf.NotAfter, notAfter)
	}
	for _, name := range []string{"mx.example.com", "mx2.example.com", "192.0.2.25"} {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: roots}); err != nil {
			t.Errorf("leaf does not verify for %s: %v", name, err)
		}
	}
}
