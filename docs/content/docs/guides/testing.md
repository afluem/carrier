---
title: Testing
weight: 5
description: Test a program that uses carrier without mail servers, DNS or waiting, and the suite carrier runs on itself.
---

## carriertest

Package `carriertest` is the harness carrier's own tests run on, for a
program to test what it does with carrier without mail servers, DNS or
waiting. A complete test of a delivery:

```go
func TestDelivers(t *testing.T) {
	mx := carriertest.NewMX(t)
	var got carrier.Outcome
	q := &memqueue.Queue{OnRecord: func(_ context.Context, _ carrier.Item, out carrier.Outcome) {
		got = out
	}}
	_, err := q.Add(t.Context(), carrier.Item{Domain: "example.com", Message: carrier.Message{
		From: "bounces@mail.example.org",
		To:   []string{"user@example.com"},
		Raw:  []byte("Subject: Hello\r\n\r\nHello.\r\n"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	e := &carrier.Engine{
		Queue: q,
		Resolver: carriertest.Resolver{
			MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}},
			IP: map[string][]netip.Addr{"mx.example.com": {netip.MustParseAddr("192.0.2.25")}},
		},
		Dialer:      carrier.Dialer{HELO: "o1.example.org", DialContext: mx.Dial},
		Destination: carriertest.AnyDestination,
	}
	defer e.Close()
	if n, err := e.Once(t.Context()); n != 1 || err != nil {
		t.Fatalf("Once = %d, %v", n, err)
	}
	if got.Status != carrier.StatusDelivered || mx.Count("MAIL") != 1 {
		t.Errorf("%s %s %v", got.Status, got.Reason, got.Err)
	}
}
```

`Once` returns when every claimed item is recorded, so the test reads
the outcome with no wait. `ExampleEngine` on pkg.go.dev is the same
setup outside a test, on `carriertest.StartMX`, which needs no
`testing.TB` and suits a dry run of a sender from `main`.

A throttle reply, a fake clock and the transitions it causes, on the
same Engine:

```go
mx := carriertest.NewMX(t, func(m *carriertest.MX) {
	m.Reply = func(line string) string {
		if strings.HasPrefix(line, "RCPT") {
			return "421 4.7.28 unusual rate"
		}
		return "" // the default reply
	}
})
clk := carriertest.NewClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
var rec carriertest.Recorder
e := &carrier.Engine{
	Queue: q,
	Resolver: carriertest.Resolver{
		MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}},
		IP: map[string][]netip.Addr{"mx.example.com": {netip.MustParseAddr("192.0.2.25")}},
	},
	Dialer:       carrier.Dialer{HELO: "o1.example.org", DialContext: mx.Dial},
	Destination:  carriertest.AnyDestination,
	Clock:        clk,
	OnTransition: rec.Add,
}
```

`MX.Dial` serves each session in memory, so the Engine opens no
connection (`NewMX` still listens on 127.0.0.1); `MX.Port`
serves the same script over TCP on 127.0.0.1 instead. `Clock.Add` moves
time and fires the Engine's waits; `Clock.Waiting` says when the Engine
waits. `MX.Lines`, `Messages`, `Connections` and `Peak` report what the
server saw; `Certificate` issues a test CA and a server certificate for
STARTTLS.

## Fuzzing and benchmarks

Fuzz targets check what a hostile server or a malformed input can do:
any byte stream as replies never panics, and a failure is an `*Error`
(temporary and of the session when `Dial` fails);
any body either is refused (`ErrBareCR`) or reaches the server with CRLF
lines, every leading dot doubled and the same text once unstuffed;
`MailHosts`, `TLSPolicy.Matches`, `Classify` and `Restore` keep their
invariants. Their seeds run with the tests;
`go test -run '^$' -fuzz '^FuzzWireBody$' -fuzztime 30s .` runs one
longer. Benchmarks (`go test -run '^$' -bench .`) cover one path under
parallel deliveries, `Paths` with many overrides, and the rate bucket;
`just bench` also runs the `spoolqueue` ones, a claim from a spool of
one million items among them.
