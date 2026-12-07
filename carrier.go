// Package carrier is the delivery engine of a mail transfer agent. It
// finds the hosts that receive mail for a domain (MailHosts) and hands
// messages to them over SMTP sessions that carry one message after
// another (Dialer, Session). An Engine takes items from a Queue the caller
// implements, keeps sessions open for reuse and adapts each sending path
// to what its provider accepts (Classify, Override), and records why each
// attempt ended (Outcome). That state lives in the Engine's process; the
// queue and anything shared between processes belong to the caller.
//
// Every failure is an *Error with the stage it happened at, the server's
// reply when there was one, and that reply classified by
// github.com/afluem/bounce.
//
// # Running an Engine
//
// Pick a Queue, add items, run:
//
//	q, err := spoolqueue.Open("/var/spool/carrier") // durable, one process per directory
//	if err != nil {
//		return err
//	}
//	defer q.Close()
//	q.OnRecord = func(_ context.Context, it carrier.Item, out carrier.Outcome) {
//		log.Println(it.ID, out.Status, out.Reason)
//	}
//	_, err = q.Add(ctx, carrier.Item{Domain: "example.com", Message: carrier.Message{
//		From: "bounces@mail.example.org",
//		To:   []string{"user@example.com"},
//		Raw:  raw,
//	}})
//	e := &carrier.Engine{
//		Queue:    q,
//		Resolver: net.DefaultResolver,
//		Dialer:   carrier.Dialer{HELO: "o1.mail.example.org"},
//	}
//	err = e.Run(ctx)
//
// The queues: spoolqueue keeps items in a local directory, memqueue in
// memory for tests, github.com/afluem/carrier/sqlqueue (its own module) in
// PostgreSQL; another store implements Queue and checks itself with
// queuetest.Run.
//
// What a program that uses carrier has to get right:
//
//   - An Item goes to the recipients of one domain, Item.Domain; a
//     message to several domains is one Item for each. Item.Check says
//     what is wrong with an item, the shipped queues' Add returns that
//     error, and Deliver bounces such an item with ReasonInvalid.
//   - Message.Raw is the whole message, headers included, signed by the
//     caller; carrier adds no header and sends it as it is, but for dot
//     stuffing and CRLF in place of a bare LF.
//   - Set Dialer.HELO, or Source.HELO in Engine.Route, to the reverse DNS
//     name of the sending address; without one EHLO sends the system
//     host name and the Engine logs a warning once.
//   - Read Outcome.Status (delivered, bounced, deferred), then
//     Outcome.Reason, a stable string. A deferred item is due at
//     Outcome.NotBefore when set. Outcome.Uncertain means the server may
//     have the message, so a retry may duplicate it. Outcome.Err is a
//     *Error: compare it with nil before returning it as an error.
//   - Limits live in the process: one Engine for each sending address,
//     budgets shared through Engine.Admit, an address moved with
//     SnapshotSource and Restore.
//   - Run and Once deliver at most Engine.PerDomain (10) items of one
//     domain at once and defer the rest with ReasonBusy; keep it at or
//     above the queue's own cap on one domain and above the Connections
//     of a path you raise.
//   - To slow or pause a provider, PreviewOverride then Override, with an
//     Actor, a Reason and an Until; Paths reads the state. Overrides only
//     lower limits.
//   - The default Engine.Destination, PublicOnly, refuses 127.0.0.1 and
//     private addresses. A test dials carriertest.MX and sets
//     Destination to carriertest.AnyDestination; ExampleEngine is that
//     setup, complete.
//
// # Encoding
//
// Outcome, PathStatus, Transition and Snapshot encode to JSON under their
// Go field names. A time.Duration (SessionLog.Took, Line.Took,
// Signal.Pause) is a number of nanoseconds, a time that is not set is
// "0001-01-01T00:00:00Z", an address that is not set is "", and Error
// keeps its cause as the text Err. Error.Result is a bounce.Result, which
// names its own fields.
package carrier

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/afluem/bounce"
)

// Message is one SMTP transaction: the envelope sender, the recipients and
// the message as it goes on the wire (RFC 5322, CRLF line ends, no dot
// stuffing). An empty From is the null reverse path of a bounce.
type Message struct {
	From string
	To   []string
	Raw  []byte
}

// Reply is what a server answered.
type Reply struct {
	// Code is the three-digit reply code, 0 when there was no reply.
	Code int
	// Enhanced is the enhanced status code (RFC 3463), such as "5.1.1",
	// when the reply carries one.
	Enhanced string
	// Text is the reply's text without the codes, its lines joined by a
	// space.
	Text string
	// Remote is the address of the server, as host:port.
	Remote string
	// QueueID is the identifier of "queued as <id>" in a reply to the
	// message, when the server sent one.
	QueueID string
}

// String returns the reply as one line, such as "550 5.1.1 no such user".
func (r Reply) String() string {
	parts := make([]string, 0, 3)
	if r.Code != 0 {
		parts = append(parts, strconv.Itoa(r.Code))
	}
	if r.Enhanced != "" {
		parts = append(parts, r.Enhanced)
	}
	if r.Text != "" {
		parts = append(parts, r.Text)
	}
	return strings.Join(parts, " ")
}

// Error is a failed step of a session or of a transaction.
type Error struct {
	// Stage is the command the failure answered.
	Stage bounce.Stage
	// Reply is the server's answer; its Code is 0 when the step failed
	// without one, such as a timeout, a closed connection or a refused
	// connect.
	Reply Reply
	// Result is Reply classified at Stage; the zero Result without a reply.
	Result bounce.Result
	// Temporary means the message may still go out on a later attempt.
	Temporary bool
	// Session means the failure concerns the session, not the message
	// (connect, greeting, EHLO, STARTTLS, a broken connection): another
	// address or host may take the message now.
	Session bool
	// Err is the underlying error.
	Err error
}

// Error returns the stage, the reply and the underlying error.
func (e *Error) Error() string {
	if e == nil {
		return "carrier: <nil>"
	}
	stage := stageName(e.Stage)
	if e.Reply.Code != 0 {
		return fmt.Sprintf("carrier: %s: %s", stage, e.Reply)
	}
	return fmt.Sprintf("carrier: %s: %v", stage, e.Err)
}

// errorJSON is Error as JSON, with Err as its message.
type errorJSON struct {
	Stage     bounce.Stage
	Reply     Reply
	Result    bounce.Result
	Temporary bool
	Session   bool
	Err       string `json:",omitempty"`
}

// MarshalJSON encodes e with Err as its message, so a stored Outcome
// keeps the cause; the sentinels it wraps are not kept, and
// Outcome.Reason names them.
func (e *Error) MarshalJSON() ([]byte, error) {
	j := errorJSON{Stage: e.Stage, Reply: e.Reply, Result: e.Result, Temporary: e.Temporary, Session: e.Session}
	if e.Err != nil {
		j.Err = e.Err.Error()
	}
	return json.Marshal(j)
}

// UnmarshalJSON decodes what MarshalJSON encodes; Err becomes an error
// with the message.
func (e *Error) UnmarshalJSON(b []byte) error {
	var j errorJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	*e = Error{Stage: j.Stage, Reply: j.Reply, Result: j.Result, Temporary: j.Temporary, Session: j.Session}
	if j.Err != "" {
		e.Err = errors.New(j.Err)
	}
	return nil
}

// Unwrap returns Err; a nil *Error, such as the Err of a delivered
// Outcome, unwraps to nil, so errors.Is(out.Err, target) is safe.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Errors a session returns inside an *Error.
var (
	// ErrNoStartTLS: the server does not offer STARTTLS and the dialer
	// requires it.
	ErrNoStartTLS = errors.New("carrier: the server does not offer STARTTLS, which is required")
	// ErrTLSHandshake wraps a failed TLS handshake. With TLSOpportunistic
	// the caller may dial the same address again with TLSOff, as MTAs do;
	// with TLSRequired the error also wraps the certificate error.
	ErrTLSHandshake = errors.New("carrier: TLS handshake failed")
	// ErrSMTPUTF8: an address is not ASCII and the server does not offer
	// SMTPUTF8 (RFC 6531).
	ErrSMTPUTF8 = errors.New("carrier: an address needs SMTPUTF8, which the server does not offer")
	// ErrTooLarge: the message is larger than the SIZE the server
	// announced (RFC 1870).
	ErrTooLarge = errors.New("carrier: the message is larger than the server accepts")
	// ErrAddress: an address or the HELO name holds a character an SMTP
	// command cannot carry, or the message has no recipient.
	ErrAddress = errors.New("carrier: invalid address")
	// ErrBareCR: the message holds a carriage return not followed by a
	// line feed, which SMTP forbids (RFC 5321 section 2.3.8) and which a
	// receiver that ends the data on it would read as the end of the
	// message (SMTP smuggling).
	ErrBareCR = errors.New("carrier: the message holds a bare carriage return")
	// ErrReplyTooLarge: a server's reply ran past MaxReply bytes; the
	// session breaks, and after the end of data the message is
	// unconfirmed.
	ErrReplyTooLarge = errors.New("carrier: the server's reply is larger than MaxReply")
	// ErrClosed: the session is closed or broken and takes no more
	// transactions.
	ErrClosed = errors.New("carrier: the session is closed")
	// ErrUnconfirmed: the session failed without a reply after the end of
	// the message was sent, so the server may have accepted it. Send never
	// sets Session with it, and the Engine does not resend it at once.
	ErrUnconfirmed = errors.New("carrier: no reply after the end of data; the message may have been delivered")
	// ErrPaused: the path from the source to the provider is paused, after
	// a throttle signal or by an Override; Outcome.NotBefore says until
	// when.
	ErrPaused = errors.New("carrier: the path is paused")
	// ErrAttemptTimeout: the attempt could not start a transaction within
	// Engine.AttemptTimeout, waiting for a session on its path.
	ErrAttemptTimeout = errors.New("carrier: no session within the attempt timeout")
)

func stageName(s bounce.Stage) string {
	switch s {
	case bounce.StageMessage:
		return "end of data"
	case bounce.StageUnknown:
		return "session"
	}
	return strings.ToUpper(string(s))
}

// replyError is the *Error of a reply with code and text at stage,
// classified by bounce: a 4xx reply is temporary and a 5xx reply
// permanent, as bounce decides failure by the reply code's class.
func replyError(stage bounce.Stage, code int, text, remote string, err error) *Error {
	e := &Error{Stage: stage, Reply: replyOf(code, text, remote), Temporary: code < 500, Err: err}
	if r, perr := bounce.NewReply(code, text); perr == nil {
		e.Result = bounce.ClassifyReply(r, stage)
	}
	return e
}

// Refuse is the *Error of a failure the sender decides itself, as if the
// receiving server had answered code and text at stage, such as a null MX
// (556 5.1.10 at RCPT).
func Refuse(stage bounce.Stage, code int, text string) *Error {
	return replyError(stage, code, text, "", nil)
}

func replyOf(code int, text, remote string) Reply {
	out := Reply{Code: code, Text: strings.ReplaceAll(text, "\n", " "), Remote: remote}
	if r, err := bounce.NewReply(code, text); err == nil {
		out.Text = r.Text()
		if !r.Status.IsZero() {
			out.Enhanced = r.Status.String()
		}
	}
	return out
}
