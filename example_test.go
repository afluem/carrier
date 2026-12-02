package carrier_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/afluem/carrier"
)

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
