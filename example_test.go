package carrier_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
	"github.com/afluem/carrier/memqueue"
)

// An Engine on a queue in memory, delivering to a scripted server: the
// shape of a test or a dry run. Production swaps memqueue for a durable
// queue, the Resolver for net.DefaultResolver, and drops DialContext and
// Destination.
func ExampleEngine() {
	ctx := context.Background()
	mx, err := carriertest.StartMX()
	if err != nil {
		fmt.Println(err)
		return
	}
	defer mx.Close()

	q := &memqueue.Queue{OnRecord: func(_ context.Context, it carrier.Item, out carrier.Outcome) {
		fmt.Println(it.Domain, out.Status, out.Reason, out.Result.Reply.Code)
	}}
	_, err = q.Add(ctx, carrier.Item{Domain: "example.com", Message: carrier.Message{
		From: "bounces@mail.example.org",
		To:   []string{"user@example.com"},
		Raw:  []byte("From: news@example.org\r\nTo: user@example.com\r\nSubject: Hello\r\n\r\nHello.\r\n"),
	}})
	if err != nil {
		fmt.Println(err)
		return
	}

	e := &carrier.Engine{
		Queue: q,
		Resolver: carriertest.Resolver{
			MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}},
			IP: map[string][]netip.Addr{"mx.example.com": {netip.MustParseAddr("192.0.2.25")}},
		},
		Dialer:      carrier.Dialer{HELO: "o1.mail.example.org", DialContext: mx.Dial},
		Destination: carriertest.AnyDestination,
	}
	defer e.Close()
	n, err := e.Once(ctx)
	fmt.Println(n, err, mx.Count("MAIL"))
	// Output:
	// example.com delivered delivered 250
	// 1 <nil> 1
}

// A queue's Add refuses an item that could never be delivered, and the
// error names the field to fix.
func ExampleItem_Check() {
	msg := carrier.Message{From: "bounces@mail.example.org", To: []string{"user@example.net"}}
	fmt.Println(carrier.Item{Message: msg}.Check())
	err := carrier.Item{Domain: "example.com", Message: msg}.Check()
	fmt.Println(err)
	fmt.Println(errors.Is(err, carrier.ErrItem))
	fmt.Println(carrier.Item{Domain: "example.net", Message: msg}.Check())
	// Output:
	// carrier: invalid item: Item.Domain is empty; set it to the recipients' domain
	// carrier: invalid item: recipient "user@example.net" is not of Item.Domain "example.com"; queue one Item for each recipient domain
	// true
	// <nil>
}

// Pausing a provider: preview what the override would hold, apply it,
// read the paths, cancel it.
func ExampleEngine_Override() {
	ctx := context.Background()
	mx, err := carriertest.StartMX()
	if err != nil {
		fmt.Println(err)
		return
	}
	defer mx.Close()
	clk := carriertest.NewClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	e := &carrier.Engine{
		Resolver: carriertest.Resolver{
			MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}},
			IP: map[string][]netip.Addr{"mx.example.com": {netip.MustParseAddr("192.0.2.25")}},
		},
		Dialer:      carrier.Dialer{HELO: "o1.mail.example.org", DialContext: mx.Dial},
		Destination: carriertest.AnyDestination,
		Clock:       clk,
	}
	defer e.Close()
	item := carrier.Item{Domain: "example.com", Message: carrier.Message{
		From: "bounces@mail.example.org",
		To:   []string{"user@example.com"},
		Raw:  []byte("Subject: Hello\r\n\r\nHello.\r\n"),
	}}
	fmt.Println(e.Deliver(ctx, item).Reason)

	_, err = e.Override(carrier.Override{Provider: "mx.example.com", Pause: true})
	fmt.Println(err)

	o := carrier.Override{
		Key:      "incident-42",
		Provider: "mx.example.com",
		Pause:    true,
		Actor:    "agent:deliverability",
		Reason:   "complaint spike",
		Until:    clk.Now().Add(time.Hour),
	}
	preview, err := e.PreviewOverride(o)
	fmt.Println(len(preview), preview[0].State, err)

	o, err = e.Override(o)
	fmt.Println(err)
	for _, p := range e.Paths() {
		fmt.Println(p.Provider, p.State, p.PauseOverride == o.ID, p.Until.Sub(clk.Now()))
	}
	out := e.Deliver(ctx, item)
	fmt.Println(out.Status, out.Reason, out.Override == o.ID, out.NotBefore.Sub(clk.Now()))

	fmt.Println(e.CancelOverride(o.ID, "agent:deliverability", "complaints back to normal"))
	fmt.Println(e.Deliver(ctx, item).Reason)
	// Output:
	// delivered
	// carrier: an override needs a reason
	// 1 paused <nil>
	// <nil>
	// mx.example.com paused true 1h0m0s
	// deferred paused-override true 1h0m0s
	// <nil>
	// delivered
}

func Example() {
	ctx := context.Background()
	d := &carrier.Dialer{
		HELO:      "o1.mail.example.org",
		LocalAddr: &net.TCPAddr{IP: net.ParseIP("10.0.0.11")},
	}
	msg := carrier.Message{
		From: "bounce@example.org",
		To:   []string{"someone@example.com"},
		Raw:  []byte("From: news@example.org\r\nTo: someone@example.com\r\nSubject: hi\r\n\r\nhello\r\n"),
	}
	hosts, err := carrier.MailHosts(ctx, net.DefaultResolver, "example.com")
	if err != nil {
		fmt.Println(err)
		return
	}
	for _, host := range hosts {
		addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			res, err := send(ctx, d, host, addr, msg)
			var e *carrier.Error
			if errors.As(err, &e) && e.Session {
				continue
			}
			fmt.Println(res.Reply, err)
			return
		}
	}
}

func send(ctx context.Context, d *carrier.Dialer, host string, addr netip.Addr, msg carrier.Message) (carrier.Result, error) {
	s, err := d.Dial(ctx, host, addr)
	if err != nil {
		return carrier.Result{}, err
	}
	defer func() { _ = s.Close() }()
	return s.Send(ctx, msg)
}
