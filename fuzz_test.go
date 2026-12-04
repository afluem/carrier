package carrier_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/afluem/bounce"
	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

func pipeDialer(serve func(net.Conn)) *carrier.Dialer {
	return &carrier.Dialer{
		HELO:           "o1.example.org",
		CommandTimeout: time.Second,
		DataTimeout:    time.Second,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go serve(server)
			return client, nil
		},
	}
}

func FuzzReplies(f *testing.F) {
	f.Add([]byte("220 ok\r\n250-mx\r\n250 SIZE 10\r\n250 ok\r\n250 ok\r\n354 go\r\n250 queued as Q1\r\n"))
	f.Add([]byte("220-a\r\n220 b\r\n250 x\r\n250 x\r\n550 5.1.1 no\r\n"))
	f.Add([]byte("220 ok\r\n250-STARTTLS\r\n250 8BITMIME\r\n421 4.7.28 slow\r\n"))
	f.Add([]byte("22"))
	f.Add([]byte("220 ok\r\n250 ok\r\n250 ok\r\n250 ok\r\n354\r\n2"))
	f.Fuzz(func(t *testing.T, script []byte) {
		d := pipeDialer(func(c net.Conn) {
			defer func() { _ = c.Close() }()
			go func() { _, _ = io.Copy(io.Discard, c) }()
			_, _ = c.Write(script)
		})
		s, err := d.Dial(t.Context(), "mx.example.org", netip.MustParseAddr("192.0.2.1"))
		if err != nil {
			var ce *carrier.Error
			if !errors.As(err, &ce) || !ce.Temporary || !ce.Session {
				t.Fatalf("Dial: %v, want a temporary session *Error", err)
			}
			return
		}
		defer func() { _ = s.Close() }()
		_, err = s.Send(t.Context(), carrier.Message{From: "a@example.org", To: []string{"b@example.com"}, Raw: []byte("Subject: x\r\n\r\nbody\r\n")})
		var ce *carrier.Error
		if err != nil && !errors.As(err, &ce) {
			t.Fatalf("Send: %v, want an *Error", err)
		}
	})
}

func FuzzWireBody(f *testing.F) {
	f.Add([]byte("Subject: x\r\n\r\nbody\r\n"))
	f.Add([]byte("a\n.\nb"))
	f.Add([]byte("a\r\n.\r\nMAIL FROM:<x@example.net>\r\n"))
	f.Add([]byte("a\r.\r\nb"))
	f.Add([]byte("."))
	f.Add([]byte(""))
	f.Add([]byte("\r\n..\r\n.\n"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		got := make(chan []byte, 1)
		d := pipeDialer(func(c net.Conn) {
			defer func() { _ = c.Close() }()
			r := bufio.NewReader(c)
			say := func(line string) { _, _ = io.WriteString(c, line+"\r\n") }
			say("220 mx.example.org")
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				switch verb := strings.ToUpper(strings.Fields(line + " x")[0]); verb {
				case "EHLO":
					say("250 mx.example.org")
				case "DATA":
					say("354 go")
					var body []byte
					for !bytes.HasSuffix(body, []byte("\r\n.\r\n")) && !bytes.Equal(body, []byte(".\r\n")) {
						b, err := r.ReadByte()
						if err != nil {
							return
						}
						body = append(body, b)
					}
					got <- body
					say("250 ok")
				case "QUIT":
					say("221 bye")
					return
				default:
					say("250 ok")
				}
			}
		})
		s, err := d.Dial(t.Context(), "mx.example.org", netip.MustParseAddr("192.0.2.1"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		_, err = s.Send(t.Context(), carrier.Message{From: "a@example.org", To: []string{"b@example.com"}, Raw: raw})
		if errors.Is(err, carrier.ErrBareCR) {
			return
		}
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
		wire := <-got
		end := len(wire) - len(".\r\n")
		for i := range end {
			switch {
			case wire[i] == '\r' && wire[i+1] != '\n':
				t.Fatalf("bare CR at %d on the wire: %q", i, wire)
			case wire[i] == '\n' && (i == 0 || wire[i-1] != '\r'):
				t.Fatalf("bare LF at %d on the wire: %q", i, wire)
			case wire[i] == '.' && (i == 0 || wire[i-1] == '\n') && wire[i+1] != '.' && i != end:
				t.Fatalf("unstuffed dot at %d on the wire: %q", i, wire)
			}
		}
		lines := strings.Split(strings.TrimSuffix(string(wire[:end]), "\r\n"), "\r\n")
		for i, l := range lines {
			lines[i] = strings.TrimPrefix(l, ".")
		}
		want := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n", "\r\n")
		if !strings.HasSuffix(want, "\r\n") {
			want += "\r\n"
		}
		if back := strings.Join(lines, "\r\n") + "\r\n"; end > 0 && back != want {
			t.Fatalf("the server reads %q, want %q", back, want)
		}
	})
}

func FuzzMailHosts(f *testing.F) {
	f.Add("mx1.example.org.", uint16(10), "mx2.example.org.", uint16(5))
	f.Add(".", uint16(0), "", uint16(0))
	f.Add("", uint16(0), "mx.example.org", uint16(0))
	f.Fuzz(func(t *testing.T, h1 string, p1 uint16, h2 string, p2 uint16) {
		r := carriertest.Resolver{MX: map[string][]*net.MX{"example.org": {{Host: h1, Pref: p1}, {Host: h2, Pref: p2}}}}
		hosts, err := carrier.MailHosts(t.Context(), r, "example.org")
		if err != nil {
			var ce *carrier.Error
			if !errors.As(err, &ce) {
				t.Fatalf("MailHosts: %v, want an *Error", err)
			}
			return
		}
		for _, h := range hosts {
			if h == "" || strings.HasSuffix(h, ".") {
				t.Fatalf("host %q in %q", h, hosts)
			}
		}
		if len(hosts) == 2 && p1 != p2 {
			first := strings.TrimSuffix(h1, ".")
			if p2 < p1 {
				first = strings.TrimSuffix(h2, ".")
			}
			if hosts[0] != first {
				t.Fatalf("hosts %q, want %q first by preference", hosts, first)
			}
		}
	})
}

func FuzzPolicyMatches(f *testing.F) {
	f.Add("*.example.org", "mx.example.org")
	f.Add("mx.example.org.", "MX.Example.org")
	f.Add("*.", ".")
	f.Fuzz(func(t *testing.T, pattern, host string) {
		p := &carrier.TLSPolicy{MX: []string{pattern}}
		upper := []byte(host)
		for i, c := range upper {
			if 'a' <= c && c <= 'z' {
				upper[i] = c - 'a' + 'A'
			}
		}
		if p.Matches(host) != p.Matches(string(upper)) {
			t.Fatalf("Matches(%q) depends on ASCII case under %q", host, pattern)
		}
		if strings.HasPrefix(pattern, "*.") && p.Matches(host) && !strings.Contains(strings.TrimSuffix(host, "."), ".") {
			t.Fatalf("%q matches the wildcard %q without a label on the left", host, pattern)
		}
	})
}

func FuzzClassify(f *testing.F) {
	f.Add(421, "4.7.28", "unusual rate", true, string(bounce.StageRCPT))
	f.Add(451, "", "[TSS04] deferred", true, string(bounce.StageMAIL))
	f.Add(0, "", "", true, string(bounce.StageConnect))
	f.Fuzz(func(t *testing.T, code int, enhanced, text string, temporary bool, stage string) {
		sig := carrier.Classify(&carrier.Error{Stage: bounce.Stage(stage), Temporary: temporary, Session: true, Reply: carrier.Reply{Code: code, Enhanced: enhanced, Text: text}})
		if sig.Class != carrier.ClassNone && (sig.Rule == "" || sig.Reference == "") {
			t.Fatalf("signal %+v without its rule and source", sig)
		}
		if !temporary && sig.Class != carrier.ClassNone {
			t.Fatalf("a permanent failure gave %+v", sig)
		}
	})
}

func FuzzRestore(f *testing.F) {
	clk := newClock()
	f.Add([]byte(`{"Version":2,"At":"2026-12-02T12:00:00Z","Paths":[{"Source":"192.0.2.1","Provider":"gmail","Limit":3,"Rate":2}]}`))
	f.Add([]byte(`{"Version":2,"Overrides":[{"Provider":"gmail","Pause":true,"Actor":"a","Reason":"r","Until":"2026-12-02T13:00:00Z"}]}`))
	f.Add([]byte(`{}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		var s carrier.Snapshot
		if json.Unmarshal(raw, &s) != nil {
			return
		}
		e := &carrier.Engine{Clock: clk}
		if _, err := e.Restore(s); err != nil {
			return
		}
		for _, p := range e.Paths() {
			if p.Limit < 1 || p.Limit > p.Ceiling || (p.RateCeiling > 0 && p.Rate > p.RateCeiling) || p.Until.Sub(clk.Now()) > carrier.MaxSignalPause+carrier.MaxOverride {
				t.Fatalf("restored path %+v outside its bounds", p)
			}
		}
		for _, o := range e.Overrides() {
			if o.Until.Sub(clk.Now()) > carrier.MaxOverride || o.Actor == "" || o.Reason == "" {
				t.Fatalf("restored override %+v outside its bounds", o)
			}
		}
		if !slices.IsSortedFunc(e.Paths(), func(a, b carrier.PathStatus) int { return a.Source.Compare(b.Source) }) {
			t.Fatal("Paths are not ordered by source")
		}
	})
}
