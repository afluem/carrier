<img alt="Afluem" src="https://raw.githubusercontent.com/afluem/design-system/main/packages/brand/assets/mark.svg" width="48" height="48">

# carrier

The delivery engine of a mail transfer agent, as a Go library.

carrier finds the hosts that receive mail for a domain and hands messages
to them over SMTP sessions that carry one message after another. Every
failure comes back with its stage, the server's reply and that reply
classified by [bounce](https://github.com/afluem/bounce), so the caller
can decide between retrying, trying another host and returning the
message.

[Go API](https://pkg.go.dev/github.com/afluem/carrier)

## Install

```
go get github.com/afluem/carrier
```

Go 1.26 or later.

## Use

```go
hosts, err := carrier.MailHosts(ctx, net.DefaultResolver, "example.com")
if err != nil {
	return err // a null MX or an unknown domain is a permanent *carrier.Error
}
d := &carrier.Dialer{HELO: "o1.mail.example.org", LocalAddr: local}
s, err := d.Dial(ctx, hosts[0], addr) // addr: one address of hosts[0]
if err != nil {
	return err // a *carrier.Error with Session set: try the next address
}
defer s.Close()
res, err := s.Send(ctx, carrier.Message{From: from, To: to, Raw: raw})
```

`Send` can run again on the same session for the next message. After a
refused transaction, `Reset` readies the session; a failure without a
reply (a timeout, a closed connection) leaves it unusable (`Usable`).

What a session does:

- STARTTLS: `TLSOpportunistic` (the default) encrypts without
  authenticating (RFC 7435) and records whether the certificate verifies
  (`Verified`); `TLSRequired` fails without STARTTLS or a certificate
  valid for the host, as an MTA-STS policy in enforce mode needs; a failed
  handshake wraps `ErrTLSHandshake` and the certificate error.
- EHLO, falling back to HELO when the server refuses EHLO.
- `SIZE` (refuses a message over the announced size before MAIL),
  `8BITMIME` (`BODY=8BITMIME` for an 8-bit message) and `SMTPUTF8` (a
  non-ASCII address needs it).
- Per-recipient results: a refused RCPT goes into `Result.Refused` and the
  message goes to the other recipients.
- A trace of every line (`Dialer.Trace`), with the body shown as its
  size.

carrier keeps no queue. Scheduling, retries, limits per sending address
and destination, and the record of each attempt belong to the caller.

## Status

Before 1.0. Planned next: a queue interface with a PostgreSQL
implementation, an engine with limits and backoff per sending address and
mailbox provider over reused sessions, MTA-STS and DANE policies, and TLS
reporting counters.

## License

Apache-2.0.
