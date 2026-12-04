package carrier_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

func TestItemCheck(t *testing.T) {
	to := func(domain string, rcpts ...string) carrier.Item {
		return carrier.Item{Domain: domain, Message: carrier.Message{From: "bounce@example.org", To: rcpts}}
	}
	for _, tc := range []struct {
		name string
		item carrier.Item
		want string
	}{
		{"one recipient of the domain", to("example.com", "user@example.com"), ""},
		{"case and trailing dot", to("Example.COM.", "user@example.com", "other@EXAMPLE.com"), ""},
		{"no at sign is left to Send", to("example.com", "user"), ""},
		{"quoted local part with an at sign", to("example.com", `"a@b"@example.com`), ""},
		{"a-label domain is not compared", to("xn--bcher-kva.example", "user@b\u00fccher.example"), ""},
		{"non-ascii recipient is not compared", to("example.com", "user@b\u00fccher.example"), ""},
		{"no domain", to("", "user@example.com"), "Item.Domain is empty"},
		{"no recipient", to("example.com"), "Item.Message.To is empty"},
		{"recipient of another domain", to("example.com", "user@example.com", "user@example.net"), `"user@example.net" is not of Item.Domain "example.com"`},
		{"subdomain is another domain", to("example.com", "user@mail.example.com"), "is not of Item.Domain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.item.Check()
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("Check = %v, want nil", err)
			case tc.want != "" && (!errors.Is(err, carrier.ErrItem) || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("Check = %v, want ErrItem with %q", err, tc.want)
			}
		})
	}
}

func TestDeliverBouncesAnItemThatFailsCheckBeforeAnyLookup(t *testing.T) {
	looked := false
	e := &carrier.Engine{
		Route: func(context.Context, carrier.Item) (carrier.Source, error) {
			looked = true
			return carrier.Source{}, nil
		},
		Resolver: carriertest.Resolver{},
	}
	for _, it := range []carrier.Item{
		{Message: carrier.Message{To: []string{"user@example.com"}}},
		{Domain: "example.com"},
		{Domain: "example.com", Message: carrier.Message{To: []string{"user@example.net"}}},
	} {
		out := e.Deliver(context.Background(), it)
		if out.Status != carrier.StatusBounced || out.Reason != carrier.ReasonInvalid || !errors.Is(out.Err, carrier.ErrItem) || out.Err.Temporary || len(out.Sessions) != 0 {
			t.Errorf("Deliver(%+v) = %s %s %v, want bounced invalid ErrItem with no session", it, out.Status, out.Reason, out.Err)
		}
		if got := carrier.Classify(out.Err); got.Class != carrier.ClassNone {
			t.Errorf("Classify = %+v, want no signal", got)
		}
	}
	if looked {
		t.Error("Route ran for an item that fails Check")
	}
}

func TestRunAndOnceRefuseAnEngineTheyCannotRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		e    *carrier.Engine
		want error
	}{
		{"no queue", &carrier.Engine{}, carrier.ErrNoQueue},
		{"HELO with a space", &carrier.Engine{Queue: &memQueue{}, Dialer: carrier.Dialer{HELO: "mail example.org"}}, carrier.ErrAddress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.e.Once(context.Background()); !errors.Is(err, tc.want) {
				t.Errorf("Once = %v, want %v", err, tc.want)
			}
			if err := tc.e.Run(context.Background()); !errors.Is(err, tc.want) {
				t.Errorf("Run = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestAnAttemptWithNoHELONameWarnsOnce(t *testing.T) {
	for _, tc := range []struct {
		name         string
		dialer, src  string
		wantWarnings int
	}{
		{"no name", "", "", 1},
		{"the Dialer's", "o1.example.org", "", 0},
		{"the Source's", "", "o1.example.org", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mx := carriertest.NewMX(t)
			var log bytes.Buffer
			q := &memQueue{items: items(3, "example.com")}
			e := engine(mx, q)
			e.Dialer.HELO = tc.dialer
			e.Route = func(context.Context, carrier.Item) (carrier.Source, error) {
				return carrier.Source{HELO: tc.src}, nil
			}
			e.Log = slog.New(slog.NewTextHandler(&log, nil))
			defer e.Close()
			if n, err := e.Once(context.Background()); n != 3 || err != nil {
				t.Fatalf("Once = %d, %v", n, err)
			}
			for id, out := range q.outcomes {
				if out.Status != carrier.StatusDelivered {
					t.Errorf("item %s: %s %s %v", id, out.Status, out.Reason, out.Err)
				}
			}
			if got := strings.Count(log.String(), "no HELO name"); got != tc.wantWarnings {
				t.Errorf("%d warnings, want %d:\n%s", got, tc.wantWarnings, log.String())
			}
		})
	}
}
