package spoolqueue_test

import (
	"context"
	"log"
	"net"
	"net/netip"
	"os"
	"os/signal"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/spoolqueue"
)

func Example() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	q, err := spoolqueue.Open("/var/spool/carrier")
	if err != nil {
		log.Fatal(err)
	}
	defer q.Close()
	q.OnRecord = func(_ context.Context, it carrier.Item, out carrier.Outcome) {
		log.Printf("%s %s %s %s", it.ID, out.Status, out.Reason, out.Provider)
	}

	public := netip.MustParseAddr("203.0.113.10")
	e := &carrier.Engine{
		Queue:    q,
		Resolver: net.DefaultResolver,
		Dialer:   carrier.Dialer{HELO: "o1.mail.example.org"},
		Route: func(context.Context, carrier.Item) (carrier.Source, error) {
			return carrier.Source{Addr: public, Local: &net.TCPAddr{IP: net.ParseIP("10.0.0.10")}, HELO: "o1.mail.example.org"}, nil
		},
		Connections: func(_ netip.Addr, provider string) int {
			if provider == "google" {
				return 3
			}
			return 0
		},
	}
	defer e.Close()

	_, err = q.Add(ctx, carrier.Item{Domain: "example.com", Message: carrier.Message{
		From: "bounces@mail.example.org",
		To:   []string{"user@example.com"},
		Raw:  []byte("From: news@example.org\r\nTo: user@example.com\r\nSubject: Hello\r\n\r\nHello.\r\n"),
	}})
	if err != nil {
		log.Fatal(err)
	}
	if err := e.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
