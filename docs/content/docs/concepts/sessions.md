---
title: Sessions
weight: 1
description: One SMTP session - STARTTLS, replies, the message on the wire and per-recipient results.
---

A `Session` is one SMTP connection that carries one message after
another. The Engine opens and reuses sessions for you; use them directly
to send one message by hand.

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
refused transaction, `Reset` readies the session; a 421 reply, which
closes the channel (RFC 5321 section 3.8), and a failure without a reply
(a timeout, a closed connection) leave it unusable (`Usable`).

## What a session does

- STARTTLS: `TLSOpportunistic` (the default) encrypts without
  authenticating (RFC 7435) and records whether the certificate verifies
  (`Verified`); `TLSRequired` fails without STARTTLS or a certificate
  valid for the host, as an MTA-STS policy in enforce mode needs; a failed
  handshake wraps `ErrTLSHandshake` and the certificate error.
- EHLO, falling back to HELO when the server answers EHLO with a 5xx
  reply. A HELO name
  with a space, a control character or a non-ASCII byte is refused before
  the connection (`ErrAddress`), so it cannot inject a command.
- Replies: a reply is read by the first digit of its code, so any 2yz
  completes a command (RFC 5321 section 4.2), and a code with no text is
  accepted. Each reply, its continuation lines included, is read up to
  `MaxReply` (64 KiB); past it the session breaks with
  `ErrReplyTooLarge`, so a hostile server cannot grow the process's
  memory, and after the end of data the message is unconfirmed.
- The message on the wire: a bare LF becomes CRLF and a dot at the start
  of a line is doubled; a carriage return not followed by a line feed is
  refused before MAIL as a permanent `ErrBareCR` (RFC 5321 section
  2.3.8), since a receiver that ends the data on it would take a second,
  smuggled message from the same connection. carrier does not rewrite
  it: the body may be DKIM-signed, so sign over CRLF line ends.
- `SIZE` (declares the size as sent and refuses a message over the
  announced size before MAIL), `8BITMIME` (`BODY=8BITMIME` for an 8-bit
  message) and `SMTPUTF8` (a non-ASCII address needs it). carrier does
  not convert a message: an 8-bit body goes as it is to a server that
  does not offer `8BITMIME`, and non-ASCII headers under an ASCII
  envelope go without `SMTPUTF8`, which RFC 6152 and RFC 6531 forbid, so
  encode for 7-bit transport before queueing when a receiver needs it.
- Timeouts: `CommandTimeout` (30s) for each command and `DataTimeout`
  (2 minutes) for the message and again for its reply. They are below
  the minimums RFC 5321 section 4.5.3.2 suggests (5 minutes for MAIL
  and RCPT, 10 for the reply after the message), a choice for a queue
  that retries; raise them on the `Dialer` for slow receivers.
- Per-recipient results: a refused RCPT goes into `Result.Refused` and the
  message goes to the other recipients. When every recipient is refused,
  `Send` returns the first temporary refusal, else the last, with every
  refusal still in `Result.Refused`: a 451 and a 550 defer the message.
- A trace of every line (`Dialer.Trace`), with the body shown as its
  size.
