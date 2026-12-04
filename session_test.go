package carrier_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afluem/bounce"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

const raw = "From: a@example.org\r\nTo: b@example.com\r\nSubject: hi\r\n\r\nhello\r\n.leading dot\r\n"

func message() carrier.Message {
	return carrier.Message{From: "bounce@example.org", To: []string{"b@example.com"}, Raw: []byte(raw)}
}

func certificate(t *testing.T, host string) (*tls.Config, *x509.CertPool) {
	t.Helper()
	return carriertest.Certificate(t, host)
}

func dialer(mx *carriertest.MX) *carrier.Dialer {
	return &carrier.Dialer{HELO: "o1.example.org", Port: mx.Port(), CommandTimeout: 2 * time.Second, DataTimeout: 2 * time.Second}
}

func dial(t *testing.T, d *carrier.Dialer, mx *carriertest.MX) *carrier.Session {
	t.Helper()
	s, err := d.Dial(t.Context(), "mx.example.com", mx.Addr())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func asError(t *testing.T, err error) *carrier.Error {
	t.Helper()
	var e *carrier.Error
	if !errors.As(err, &e) {
		t.Fatalf("error %v (%T) is not a *carrier.Error", err, err)
	}
	return e
}

func TestSendOverVerifiedTLS(t *testing.T) {
	cfg, roots := certificate(t, "mx.example.com")
	mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.TLS = cfg })
	d := dialer(mx)
	d.RootCAs = roots
	var trace []string
	d.Trace = func(from, text string, _ time.Duration) { trace = append(trace, from+" "+text) }
	s := dial(t, d, mx)

	if s.TLS() == nil || !s.Verified() || !s.OfferedStartTLS() {
		t.Fatalf("TLS %v, verified %v, offered %v; want a verified TLS session", s.TLS(), s.Verified(), s.OfferedStartTLS())
	}
	res, err := s.Send(t.Context(), message())
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	want := carrier.Reply{Code: 250, Enhanced: "2.0.0", Text: "Ok: queued as Q1", Remote: s.Remote(), QueueID: "Q1"}
	if res.Reply != want || len(res.Refused) != 0 {
		t.Errorf("Send = %+v, want reply %+v", res, want)
	}
	if got := mx.Messages(); len(got) != 1 || got[0] != strings.ReplaceAll(raw, "\r\n", "\n") {
		t.Errorf("server got %q", got)
	}
	if !slices.Contains(mx.Lines(), "MAIL FROM:<bounce@example.org>") || !slices.Contains(mx.Lines(), "EHLO o1.example.org") {
		t.Errorf("commands %q", mx.Lines())
	}
	if s.Sent() != 1 {
		t.Errorf("Sent = %d, want 1", s.Sent())
	}
	joined := strings.Join(trace, "\n")
	if !strings.Contains(joined, "certificate verified") || !strings.Contains(joined, "C <message, ") || strings.Contains(joined, "hello") {
		t.Errorf("trace does not show TLS and the size without the body:\n%s", joined)
	}
}

func TestSessionCarriesMessages(t *testing.T) {
	mx := carriertest.NewMX(t)
	s := dial(t, dialer(mx), mx)
	for i := range 3 {
		res, err := s.Send(t.Context(), message())
		if err != nil {
			t.Fatalf("Send %d: %v", i, err)
		}
		if want := "Q" + string(rune('1'+i)); res.Reply.QueueID != want {
			t.Errorf("Send %d queue ID %q, want %q", i, res.Reply.QueueID, want)
		}
	}
	if mx.Connections() != 1 || s.Sent() != 3 {
		t.Errorf("connections %d, sent %d; want 1 and 3", mx.Connections(), s.Sent())
	}
}

func TestRefusedRecipient(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if line == "RCPT TO:<gone@example.com>" {
				return "550 5.1.1 <gone@example.com>: Recipient address rejected"
			}
			return ""
		}
	})
	s := dial(t, dialer(mx), mx)
	m := message()
	m.To = []string{"gone@example.com", "b@example.com"}
	res, err := s.Send(t.Context(), m)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(res.Refused) != 1 || res.Refused[0].To != "gone@example.com" {
		t.Fatalf("Refused = %+v, want gone@example.com", res.Refused)
	}
	e := res.Refused[0].Err
	if e.Temporary || e.Session || e.Stage != bounce.StageRCPT || e.Result.Category != bounce.CategoryRecipientUnknown || e.Reply.Enhanced != "5.1.1" {
		t.Errorf("refusal %+v, want a permanent recipient_unknown at RCPT", e)
	}
	if res.Reply.Code != 250 || len(mx.Messages()) != 1 {
		t.Errorf("reply %+v, delivered %d; want the message to the other recipient", res.Reply, len(mx.Messages()))
	}
}

func TestEveryRecipientRefused(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") && !strings.Contains(line, "ok@") {
				return "452 4.2.2 Mailbox full"
			}
			return ""
		}
	})
	s := dial(t, dialer(mx), mx)
	_, err := s.Send(t.Context(), message())
	e := asError(t, err)
	if !e.Temporary || e.Session || e.Stage != bounce.StageRCPT || e.Reply.Code != 452 {
		t.Errorf("error %+v, want a temporary RCPT failure with the reply", e)
	}
	if slices.Contains(mx.Lines(), "DATA") {
		t.Error("DATA was sent with no recipient accepted")
	}
	if err := s.Reset(t.Context()); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	m := message()
	m.To = []string{"ok@example.com"}
	if _, err := s.Send(t.Context(), m); err != nil || !s.Usable() {
		t.Errorf("Send after Reset: %v, usable %v", err, s.Usable())
	}
}

func TestMessageRefused(t *testing.T) {
	for _, tc := range []struct {
		reply     string
		temporary bool
		category  bounce.Category
	}{
		{"451 4.7.28 Our system has detected an unusual rate of mail", true, bounce.CategoryRateLimited},
		{"554 5.7.1 Message rejected as spam", false, bounce.CategoryPolicy},
	} {
		t.Run(tc.reply[:3], func(t *testing.T) {
			mx := carriertest.NewMX(t, func(m *carriertest.MX) {
				m.Reply = func(line string) string {
					if line == "." {
						return tc.reply
					}
					return ""
				}
			})
			s := dial(t, dialer(mx), mx)
			_, err := s.Send(t.Context(), message())
			e := asError(t, err)
			if e.Temporary != tc.temporary || e.Session || e.Stage != bounce.StageMessage || e.Result.Category != tc.category {
				t.Errorf("error %+v, want temporary %v %s at the end of data", e, tc.temporary, tc.category)
			}
			if !s.Usable() || s.Sent() != 0 {
				t.Errorf("usable %v, sent %d; a refused message keeps the session", s.Usable(), s.Sent())
			}
		})
	}
}

func TestGreetingRefused(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.Greeting = "421 4.7.28 Try again later, too many connections" })
	_, err := dialer(mx).Dial(t.Context(), "mx.example.com", mx.Addr())
	e := asError(t, err)
	if !e.Temporary || !e.Session || e.Stage != bounce.StageConnect || e.Result.Category != bounce.CategoryRateLimited {
		t.Errorf("error %+v, want a temporary session failure classified rate_limited", e)
	}
}

func TestStartTLS(t *testing.T) {
	t.Run("required and not offered", func(t *testing.T) {
		mx := carriertest.NewMX(t)
		d := dialer(mx)
		d.TLS = carrier.TLSRequired
		_, err := d.Dial(t.Context(), "mx.example.com", mx.Addr())
		if e := asError(t, err); !errors.Is(err, carrier.ErrNoStartTLS) || !e.Session || !e.Temporary {
			t.Errorf("error %v, want ErrNoStartTLS on the session", err)
		}
		if slices.Contains(mx.Lines(), "MAIL FROM:<bounce@example.org>") {
			t.Error("the session went on in clear text")
		}
	})
	t.Run("opportunistic and not offered", func(t *testing.T) {
		mx := carriertest.NewMX(t)
		s := dial(t, dialer(mx), mx)
		if s.TLS() != nil || s.OfferedStartTLS() {
			t.Errorf("TLS %v, offered %v; want clear text", s.TLS(), s.OfferedStartTLS())
		}
	})
	t.Run("required with an untrusted certificate", func(t *testing.T) {
		cfg, _ := certificate(t, "mx.example.com")
		mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.TLS = cfg })
		d := dialer(mx)
		d.TLS = carrier.TLSRequired
		d.RootCAs = x509.NewCertPool()
		_, err := d.Dial(t.Context(), "mx.example.com", mx.Addr())
		var unknown x509.UnknownAuthorityError
		if !errors.Is(err, carrier.ErrTLSHandshake) || !errors.As(err, &unknown) {
			t.Errorf("error %v, want ErrTLSHandshake wrapping x509.UnknownAuthorityError", err)
		}
	})
	t.Run("required with another host's certificate", func(t *testing.T) {
		cfg, roots := certificate(t, "other.example.net")
		mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.TLS = cfg })
		d := dialer(mx)
		d.TLS, d.RootCAs = carrier.TLSRequired, roots
		_, err := d.Dial(t.Context(), "mx.example.com", mx.Addr())
		var host x509.HostnameError
		if !errors.Is(err, carrier.ErrTLSHandshake) || !errors.As(err, &host) {
			t.Errorf("error %v, want ErrTLSHandshake wrapping x509.HostnameError", err)
		}
	})
	t.Run("opportunistic with an untrusted certificate", func(t *testing.T) {
		cfg, _ := certificate(t, "mx.example.com")
		mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.TLS = cfg })
		d := dialer(mx)
		d.RootCAs = x509.NewCertPool()
		s := dial(t, d, mx)
		if s.TLS() == nil || s.Verified() {
			t.Errorf("TLS %v, verified %v; want TLS without verification", s.TLS(), s.Verified())
		}
		if _, err := s.Send(t.Context(), message()); err != nil {
			t.Errorf("Send: %v", err)
		}
	})
	t.Run("off", func(t *testing.T) {
		cfg, _ := certificate(t, "mx.example.com")
		mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.TLS = cfg })
		d := dialer(mx)
		d.TLS = carrier.TLSOff
		s := dial(t, d, mx)
		if s.TLS() != nil || slices.Contains(mx.Lines(), "STARTTLS") {
			t.Error("TLSOff started TLS")
		}
	})
}

func TestHELOFallback(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "EHLO") {
				return "502 5.5.2 Error: command not recognized"
			}
			return ""
		}
	})
	s := dial(t, dialer(mx), mx)
	if !slices.Contains(mx.Lines(), "HELO o1.example.org") {
		t.Errorf("commands %q, want HELO after a refused EHLO", mx.Lines())
	}
	if _, ok := s.Extension("8BITMIME"); ok {
		t.Error("a HELO session has extensions")
	}
	if _, err := s.Send(t.Context(), message()); err != nil {
		t.Errorf("Send: %v", err)
	}
}

func TestAPositiveReplyIsReadByItsFirstDigit(t *testing.T) {
	for _, tc := range []struct{ name, at, reply string }{
		{"251 to the message", ".", "251 2.0.0 accepted"},
		{"200 to the message", ".", "200 ok"},
		{"a code with no text to the message", ".", "250"},
		{"a code with no text to MAIL", "MAIL", "250"},
		{"251 to MAIL", "MAIL", "251 ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mx := carriertest.NewMX(t, func(m *carriertest.MX) {
				m.Reply = func(line string) string {
					if strings.HasPrefix(line, tc.at) {
						return tc.reply
					}
					return ""
				}
			})
			s := dial(t, dialer(mx), mx)
			res, err := s.Send(t.Context(), message())
			if err != nil || s.Sent() != 1 || !s.Usable() {
				t.Fatalf("Send = %+v, %v; sent %d, usable %v; want delivered on a %s reply", res, err, s.Sent(), s.Usable(), tc.reply)
			}
			if tc.at == "." && res.Reply.Code != int(tc.reply[0]-'0')*100+int(tc.reply[1]-'0')*10+int(tc.reply[2]-'0') {
				t.Errorf("reply %+v, want the code of %q", res.Reply, tc.reply)
			}
		})
	}
}

func TestMailParameters(t *testing.T) {
	t.Run("size counts the message as sent", func(t *testing.T) {
		mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.Extensions = append(m.Extensions, "SIZE 1000") })
		s := dial(t, dialer(mx), mx)
		m := message()
		m.Raw = []byte("Subject: hi\n\nbody")
		if _, err := s.Send(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		if want := "MAIL FROM:<bounce@example.org> SIZE=21"; !slices.Contains(mx.Lines(), want) {
			t.Errorf("commands %q, want %q: two bare LF and a missing final CRLF", mx.Lines(), want)
		}
	})
	t.Run("size and 8bit", func(t *testing.T) {
		mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.Extensions = append(m.Extensions, "SIZE 1000") })
		s := dial(t, dialer(mx), mx)
		m := message()
		m.Raw = []byte("Subject: caf\xc3\xa9\r\n\r\nol\xc3\xa1\r\n")
		if _, err := s.Send(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		if want := "MAIL FROM:<bounce@example.org> SIZE=24 BODY=8BITMIME"; !slices.Contains(mx.Lines(), want) {
			t.Errorf("commands %q, want %q", mx.Lines(), want)
		}
	})
	t.Run("too large", func(t *testing.T) {
		mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.Extensions = append(m.Extensions, "SIZE 10") })
		s := dial(t, dialer(mx), mx)
		_, err := s.Send(t.Context(), message())
		e := asError(t, err)
		if !errors.Is(err, carrier.ErrTooLarge) || e.Temporary || e.Result.Category != bounce.CategoryMessageTooLarge {
			t.Errorf("error %+v, want a permanent message_too_large", e)
		}
		if slices.ContainsFunc(mx.Lines(), func(l string) bool { return strings.HasPrefix(l, "MAIL") }) {
			t.Error("MAIL was sent for a message over SIZE")
		}
	})
	t.Run("smtputf8 offered", func(t *testing.T) {
		mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.Extensions = append(m.Extensions, "SMTPUTF8") })
		s := dial(t, dialer(mx), mx)
		m := message()
		m.To = []string{"josé@example.com"}
		if _, err := s.Send(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(mx.Lines(), "MAIL FROM:<bounce@example.org> SMTPUTF8") {
			t.Errorf("commands %q, want SMTPUTF8 on MAIL", mx.Lines())
		}
	})
	t.Run("smtputf8 not offered", func(t *testing.T) {
		mx := carriertest.NewMX(t)
		s := dial(t, dialer(mx), mx)
		m := message()
		m.To = []string{"josé@example.com"}
		_, err := s.Send(t.Context(), m)
		if e := asError(t, err); !errors.Is(err, carrier.ErrSMTPUTF8) || e.Temporary || e.Reply.Code != 553 {
			t.Errorf("error %+v, want a permanent ErrSMTPUTF8 with 553 for the recipient", e)
		}
		m = message()
		m.From = "josé@example.org"
		_, err = s.Send(t.Context(), m)
		if e := asError(t, err); !errors.Is(err, carrier.ErrSMTPUTF8) || e.Temporary || e.Reply.Code != 550 {
			t.Errorf("error %+v, want a permanent ErrSMTPUTF8 with 550 for the sender (RFC 6531 section 3.5)", e)
		}
	})
	t.Run("invalid address", func(t *testing.T) {
		mx := carriertest.NewMX(t)
		s := dial(t, dialer(mx), mx)
		for _, to := range []string{"a@example.com>\r\nRCPT TO:<b@example.com", "a b@example.com", ""} {
			m := message()
			m.To = []string{to}
			if to == "" {
				m.To = nil
			}
			if _, err := s.Send(t.Context(), m); !errors.Is(err, carrier.ErrAddress) {
				t.Errorf("To %q: error %v, want ErrAddress", to, err)
			}
		}
		if slices.ContainsFunc(mx.Lines(), func(l string) bool { return strings.HasPrefix(l, "MAIL") }) {
			t.Error("MAIL was sent for an invalid address")
		}
	})
	t.Run("bare CR", func(t *testing.T) {
		mx := carriertest.NewMX(t)
		s := dial(t, dialer(mx), mx)
		for _, body := range []string{"a\r.\r\nb\r\n", "a\rb\r\n", "a\r\nb\r"} {
			m := message()
			m.Raw = []byte("Subject: x\r\n\r\n" + body)
			_, err := s.Send(t.Context(), m)
			if e := asError(t, err); !errors.Is(err, carrier.ErrBareCR) || e.Temporary || e.Session {
				t.Errorf("body %q: error %v, want a permanent ErrBareCR", body, err)
			}
		}
		if slices.ContainsFunc(mx.Lines(), func(l string) bool { return strings.HasPrefix(l, "MAIL") }) {
			t.Error("MAIL was sent for a message with a bare CR")
		}
		m := message()
		m.Raw = []byte("Subject: x\r\n\r\nline one\nline two\r\n")
		if _, err := s.Send(t.Context(), m); err != nil || !s.Usable() {
			t.Errorf("Send with bare LF after the refusals: %v, usable %v; want sent on the same session", err, s.Usable())
		}
	})
	t.Run("null reverse path", func(t *testing.T) {
		mx := carriertest.NewMX(t)
		s := dial(t, dialer(mx), mx)
		m := message()
		m.From = ""
		if _, err := s.Send(t.Context(), m); err != nil || !slices.Contains(mx.Lines(), "MAIL FROM:<>") {
			t.Errorf("Send: %v, commands %q", err, mx.Lines())
		}
	})
}

func TestBrokenSession(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") {
				return "hang"
			}
			return ""
		}
	})
	s := dial(t, dialer(mx), mx)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := s.Send(ctx, message())
	e := asError(t, err)
	if took := time.Since(start); took > time.Second {
		t.Errorf("Send took %v after its context ended", took)
	}
	if !e.Temporary || !e.Session || e.Reply.Code != 0 || s.Usable() {
		t.Errorf("error %+v, usable %v; want a temporary session failure that breaks the session", e, s.Usable())
	}
	if _, err := s.Send(t.Context(), message()); !errors.Is(err, carrier.ErrClosed) {
		t.Errorf("Send on a broken session: %v, want ErrClosed", err)
	}
	if err := s.Reset(t.Context()); !errors.Is(err, carrier.ErrClosed) {
		t.Errorf("Reset on a broken session: %v, want ErrClosed", err)
	}
}

func TestConnectRefused(t *testing.T) {
	mx := carriertest.NewMX(t)
	d := dialer(mx)
	_ = mx.Close()
	_, err := d.Dial(t.Context(), "mx.example.com", mx.Addr())
	if e := asError(t, err); !e.Temporary || !e.Session || e.Stage != bounce.StageConnect {
		t.Errorf("error %+v, want a temporary session failure at connect", e)
	}
}

func TestCloseSendsQuit(t *testing.T) {
	mx := carriertest.NewMX(t)
	s, err := dialer(mx).Dial(t.Context(), "mx.example.com", mx.Addr())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for !slices.Contains(mx.Lines(), "QUIT") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !slices.Contains(mx.Lines(), "QUIT") || s.Usable() {
		t.Errorf("commands %q, usable %v; want QUIT and an unusable session", mx.Lines(), s.Usable())
	}
}

func TestAnUnconfirmedSendBreaksTheSession(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if line == "." {
				return "close"
			}
			return ""
		}
	})
	s := dial(t, dialer(mx), mx)
	msg := carrier.Message{From: "bounce@example.org", To: []string{"ana@example.com"}, Raw: []byte("Subject: hi\r\n\r\nhello\r\n")}
	if _, err := s.Send(t.Context(), msg); !errors.Is(err, carrier.ErrUnconfirmed) {
		t.Fatalf("Send: %v, want ErrUnconfirmed", err)
	}
	if s.Usable() {
		t.Error("the session is usable after an unconfirmed send")
	}
	if _, err := s.Send(t.Context(), msg); !errors.Is(err, carrier.ErrClosed) {
		t.Errorf("second Send: %v, want ErrClosed", err)
	}
}

func TestDialRefusesAnInvalidHELO(t *testing.T) {
	mx := carriertest.NewMX(t)
	for _, name := range []string{"o1.example.org\r\nNOOP injected", "o1.example.org\nRSET", "o1 example.org", "o1.exampl\x00e.org", "o1.exámple.org", "o1.example.org\x7f"} {
		d := dialer(mx)
		d.HELO = name
		_, err := d.Dial(t.Context(), "mx.example.com", mx.Addr())
		var ce *carrier.Error
		if !errors.As(err, &ce) || !errors.Is(err, carrier.ErrAddress) || ce.Stage != bounce.StageHELO || !ce.Temporary || !ce.Session {
			t.Errorf("Dial with HELO %q: %v, want a temporary session error wrapping ErrAddress", name, err)
		}
	}
	if n := mx.Connections(); n != 0 {
		t.Errorf("%d connections, want none for an invalid HELO", n)
	}
	for _, name := range []string{"o1.example.org", "[192.0.2.1]", "[IPv6:2001:db8::1]"} {
		d := dialer(mx)
		d.HELO = name
		s, err := d.Dial(t.Context(), "mx.example.com", mx.Addr())
		if err != nil {
			t.Errorf("Dial with HELO %q: %v", name, err)
			continue
		}
		_ = s.Close()
	}
	if got := mx.Lines(); !slices.Contains(got, "EHLO [IPv6:2001:db8::1]") {
		t.Errorf("lines %q, want the address literal in EHLO", got)
	}
}

func TestAnEngineWithAnInvalidHELODefers(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Route = func(context.Context, carrier.Item) (carrier.Source, error) {
		return carrier.Source{HELO: "o1.example.org\r\nNOOP injected"}, nil
	}
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if out.Status != carrier.StatusDeferred || !errors.Is(out.Err, carrier.ErrAddress) || mx.Connections() != 0 {
		t.Fatalf("outcome %s %v, %d connections; want deferred on ErrAddress before any connection", out.Status, out.Err, mx.Connections())
	}
}

func TestDialContextReplacesTheTCPDial(t *testing.T) {
	mx := carriertest.NewMX(t)
	var bounded bool
	d := &carrier.Dialer{HELO: "o1.example.org", DialTimeout: time.Second, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		dl, ok := ctx.Deadline()
		bounded = ok && time.Until(dl) <= time.Second && network == "tcp" && address == "192.0.2.25:25"
		return mx.Dial(ctx, network, address)
	}}
	s, err := d.Dial(t.Context(), "mx.example.com", netip.MustParseAddr("192.0.2.25"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !bounded || s.Remote() != "192.0.2.25:25" {
		t.Errorf("bounded %v, remote %s; want the hook called within DialTimeout for the address", bounded, s.Remote())
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := mx.Dial(ctx, "tcp", "192.0.2.25:25"); err == nil {
		t.Error("MX.Dial with an ended context succeeded")
	}
}

func TestAReplyPastMaxReplyBreaksTheSession(t *testing.T) {
	t.Run("greeting", func(t *testing.T) {
		client, server := net.Pipe()
		t.Cleanup(func() { _ = server.Close() })
		go func() {
			w := bufio.NewWriter(server)
			line := "220-" + strings.Repeat("x", 1000) + "\r\n"
			for range 64 * 1024 {
				if _, err := w.WriteString(line); err != nil {
					return
				}
			}
			_, _ = w.WriteString("220 ok\r\n")
			_ = w.Flush()
		}()
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		d := &carrier.Dialer{HELO: "mail.example.com", DialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
		_, err := d.Dial(t.Context(), "mx.example.org", netip.MustParseAddr("192.0.2.1"))
		runtime.ReadMemStats(&after)
		if e := asError(t, err); !errors.Is(err, carrier.ErrReplyTooLarge) || !e.Temporary || !e.Session {
			t.Errorf("Dial: %v, want a temporary session error wrapping ErrReplyTooLarge", err)
		}
		if mib := (after.TotalAlloc - before.TotalAlloc) >> 20; mib > 8 {
			t.Errorf("a 64 MiB greeting allocated %d MiB", mib)
		}
	})
	t.Run("a long EHLO list fits", func(t *testing.T) {
		mx := carriertest.NewMX(t, func(m *carriertest.MX) {
			m.Reply = func(line string) string {
				if strings.HasPrefix(line, "EHLO") {
					return strings.Repeat("250-X-"+strings.Repeat("A", 400)+"\r\n", 100) + "250 SIZE 1000000"
				}
				return ""
			}
		})
		s := dial(t, dialer(mx), mx)
		if _, ok := s.Extension("SIZE"); !ok {
			t.Error("the last extension of a 40 KB EHLO reply was lost")
		}
		if _, err := s.Send(t.Context(), message()); err != nil {
			t.Errorf("Send after a long EHLO: %v", err)
		}
	})
	t.Run("after STARTTLS", func(t *testing.T) {
		cfg, roots := certificate(t, "mx.example.com")
		var ehlo atomic.Int32
		mx := carriertest.NewMX(t, func(m *carriertest.MX) {
			m.TLS = cfg
			m.Reply = func(line string) string {
				if strings.HasPrefix(line, "EHLO") && ehlo.Add(1) == 2 {
					return "250 " + strings.Repeat("x", 2*carrier.MaxReply)
				}
				return ""
			}
		})
		d := dialer(mx)
		d.RootCAs = roots
		_, err := d.Dial(t.Context(), "mx.example.com", mx.Addr())
		if !errors.Is(err, carrier.ErrReplyTooLarge) {
			t.Errorf("Dial: %v, want ErrReplyTooLarge on the EHLO over TLS", err)
		}
	})
	t.Run("after the end of data", func(t *testing.T) {
		mx := carriertest.NewMX(t, func(m *carriertest.MX) {
			m.Reply = func(line string) string {
				if line == "." {
					return "250 " + strings.Repeat("x", 2*carrier.MaxReply)
				}
				return ""
			}
		})
		s := dial(t, dialer(mx), mx)
		_, err := s.Send(t.Context(), message())
		if !errors.Is(err, carrier.ErrUnconfirmed) || !errors.Is(err, carrier.ErrReplyTooLarge) || s.Usable() {
			t.Errorf("Send: %v, usable %v; want unconfirmed on a reply past MaxReply and the session broken", err, s.Usable())
		}
	})
}

func TestMaxReplyCountsWhatIsAlreadyBuffered(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
		want bool
	}{
		{"past MaxReply", carrier.MaxReply + 1000, true},
		{"within MaxReply", carrier.MaxReply - 4096, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			t.Cleanup(func() { _ = server.Close() })
			go func() {
				buf := make([]byte, 512)
				for {
					if _, err := server.Read(buf); err != nil {
						return
					}
				}
			}()
			go func() {
				ehlo := "250 " + strings.Repeat("x", tc.size-len("250 \r\n")) + "\r\n"
				_, _ = server.Write([]byte("220 ok\r\n" + ehlo))
			}()
			d := &carrier.Dialer{HELO: "mail.example.com", TLS: carrier.TLSOff, CommandTimeout: time.Second, DialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
			s, err := d.Dial(t.Context(), "mx.example.org", netip.MustParseAddr("192.0.2.1"))
			if s != nil {
				t.Cleanup(func() { _ = s.Close() })
			}
			if got := errors.Is(err, carrier.ErrReplyTooLarge); got != tc.want {
				t.Errorf("Dial with a %d-byte EHLO reply sent with the greeting: %v, want ErrReplyTooLarge %v", tc.size, err, tc.want)
			}
		})
	}
}
