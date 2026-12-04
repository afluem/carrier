package carrier

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/textproto"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/afluem/bounce"
)

// Defaults of Dialer.
const (
	DefaultPort           = 25
	DefaultDialTimeout    = 10 * time.Second
	DefaultCommandTimeout = 30 * time.Second
	DefaultDataTimeout    = 2 * time.Minute
	// MaxReply is the size past which a session stops reading one reply,
	// its continuation lines included; the last read may pass it by less
	// than 4096 bytes. RFC 5321 section 4.5.3.1.5 sets a reply line at
	// 512 bytes, so a real server stays far below it.
	MaxReply = 64 << 10
)

// TLSMode is when a session starts TLS.
type TLSMode int

// When a session starts TLS.
const (
	// TLSOpportunistic starts TLS when the server offers it, without
	// authenticating the server (RFC 7435), and goes on in clear text when
	// it does not offer it. Session.Verified records whether the chain
	// holds for the host.
	TLSOpportunistic TLSMode = iota
	// TLSRequired fails the session when the server does not offer
	// STARTTLS or its certificate does not verify for the host, as an
	// MTA-STS policy in enforce mode requires (RFC 8461).
	TLSRequired
	// TLSOff never starts TLS.
	TLSOff
)

// Dialer opens sessions to mail hosts. The zero Dialer sends EHLO with
// the host name of the process from any local address to port 25. Zero
// durations take the defaults.
type Dialer struct {
	// HELO is the name sent in EHLO, which should be the reverse DNS name
	// of LocalAddr. Dial refuses one with a space, a control character or
	// a non-ASCII byte, before it connects.
	HELO string
	// LocalAddr is the local address the connection leaves from, such as
	// the private address behind a sending IP.
	LocalAddr net.Addr
	// Port is the port dialed, 25 when zero.
	Port int
	// TLS is when sessions start TLS.
	TLS TLSMode
	// RootCAs verifies server certificates; nil uses the system's roots.
	RootCAs *x509.CertPool
	// DialTimeout bounds the TCP connection, CommandTimeout each command
	// and its reply, DataTimeout the message and then, again, the reply
	// after it. The defaults are below the minimums RFC 5321 section
	// 4.5.3.2 suggests (5 minutes for a command, 10 for the reply after
	// the message), so a queue retries a stalled server sooner.
	DialTimeout    time.Duration
	CommandTimeout time.Duration
	DataTimeout    time.Duration
	// Trace, when set, receives each line of a session as it happens:
	// "C" for what the client sent, "S" for what the server replied, and
	// how long the step took. The message body is traced as its size.
	Trace func(from, text string, took time.Duration)
	// DialContext, when set, opens the connection in place of a TCP dial
	// from LocalAddr, within DialTimeout; a simulation passes
	// carriertest.MX.Dial to run without sockets.
	DialContext func(ctx context.Context, network, address string) (net.Conn, error)
}

// Session is one SMTP connection to a mail host. It carries one
// transaction at a time; a Session is not safe for concurrent use.
type Session struct {
	host     string
	remote   string
	conn     net.Conn
	text     *textproto.Conn
	ext      map[string]string
	timeouts Dialer
	trace    func(from, text string, took time.Duration)
	offered  bool
	state    *tls.ConnectionState
	verified bool
	sent     int
	broken   bool
	limit    *replyLimit
}

// replyLimit counts the bytes read for one reply under the text layer
// and fails the read past MaxReply; start counts the bytes the text layer
// already holds against it.
type replyLimit struct {
	net.Conn
	left int
}

func (r *replyLimit) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, ErrReplyTooLarge
	}
	n, err := r.Conn.Read(p)
	r.left -= n
	return n, err
}

// start readies the count for the next reply: MaxReply less what the
// text layer read ahead, which belongs to that reply or a later one.
func (s *Session) start() {
	s.limit.left = MaxReply - s.text.R.Buffered()
}

// setText reads and writes the SMTP lines of conn, each reply within
// MaxReply.
func (s *Session) setText(conn net.Conn) {
	s.limit = &replyLimit{Conn: conn}
	s.text = textproto.NewConn(s.limit)
}

// Dial connects to addr, which serves host, and sets the session up: the
// greeting, EHLO (HELO when the server refuses EHLO), and STARTTLS as
// d.TLS asks, with the certificate checked for host. Every failure is a
// temporary *Error with Session set: it says nothing about the message.
func (d *Dialer) Dial(ctx context.Context, host string, addr netip.Addr) (*Session, error) {
	cfg := d.withDefaults()
	remote := net.JoinHostPort(addr.String(), strconv.Itoa(cfg.Port))
	if !validHELO(cfg.HELO) {
		return nil, &Error{Stage: bounce.StageHELO, Reply: Reply{Remote: remote}, Temporary: true, Session: true, Err: fmt.Errorf("%w: HELO name %q", ErrAddress, cfg.HELO)}
	}
	var conn net.Conn
	var err error
	if cfg.DialContext != nil {
		dctx, cancel := context.WithTimeout(ctx, cfg.DialTimeout)
		conn, err = cfg.DialContext(dctx, "tcp", remote)
		cancel()
	} else {
		nd := net.Dialer{Timeout: cfg.DialTimeout, LocalAddr: cfg.LocalAddr}
		conn, err = nd.DialContext(ctx, "tcp", remote)
	}
	if err != nil {
		return nil, &Error{Stage: bounce.StageConnect, Reply: Reply{Remote: remote}, Temporary: true, Session: true, Err: err}
	}
	s := &Session{host: host, remote: remote, conn: conn, timeouts: cfg, trace: cfg.Trace}
	s.setText(conn)
	if err := s.setup(ctx, cfg); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return s, nil
}

// validHELO reports whether name can go in EHLO as one argument: no
// space, control character or non-ASCII byte.
func validHELO(name string) bool {
	for i := range len(name) {
		if name[i] <= ' ' || name[i] >= 0x7f {
			return false
		}
	}
	return true
}

func (d *Dialer) withDefaults() Dialer {
	cfg := *d
	if cfg.Port == 0 {
		cfg.Port = DefaultPort
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = DefaultDialTimeout
	}
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = DefaultCommandTimeout
	}
	if cfg.DataTimeout <= 0 {
		cfg.DataTimeout = DefaultDataTimeout
	}
	if cfg.HELO == "" {
		cfg.HELO = "localhost"
		if h, err := os.Hostname(); err == nil && h != "" {
			cfg.HELO = h
		}
	}
	return cfg
}

func (s *Session) setup(ctx context.Context, cfg Dialer) error {
	if _, _, err := s.read(ctx, cfg.CommandTimeout, 2); err != nil {
		return s.setupError(bounce.StageConnect, err)
	}
	if err := s.hello(ctx, cfg.HELO); err != nil {
		return s.setupError(bounce.StageHELO, err)
	}
	if cfg.TLS == TLSOff {
		return nil
	}
	_, s.offered = s.ext["STARTTLS"]
	if !s.offered {
		if cfg.TLS == TLSOpportunistic {
			return nil
		}
		return &Error{Stage: bounce.StageHELO, Reply: Reply{Remote: s.remote}, Temporary: true, Session: true, Err: ErrNoStartTLS}
	}
	if _, _, err := s.cmd(ctx, cfg.CommandTimeout, 2, "STARTTLS"); err != nil {
		return s.setupError(bounce.StageHELO, err)
	}
	tc := &tls.Config{ServerName: s.host, RootCAs: cfg.RootCAs, MinVersion: tls.VersionTLS12}
	if cfg.TLS == TLSOpportunistic {
		tc.InsecureSkipVerify = true //nolint:gosec // G402: opportunistic TLS (RFC 7435) encrypts without authenticating; Verify records whether the chain holds
	}
	tlsConn := tls.Client(s.conn, tc)
	hctx, cancel := context.WithTimeout(ctx, cfg.CommandTimeout)
	defer cancel()
	start := time.Now()
	if err := tlsConn.HandshakeContext(hctx); err != nil {
		s.line("S", "TLS handshake failed: "+err.Error(), time.Since(start))
		return &Error{Stage: bounce.StageHELO, Reply: Reply{Remote: s.remote}, Temporary: true, Session: true, Err: fmt.Errorf("%w: %w", ErrTLSHandshake, err)}
	}
	state := tlsConn.ConnectionState()
	s.state = &state
	s.verified = Verify(state, s.host, cfg.RootCAs) == nil
	s.line("S", fmt.Sprintf("TLS %s %s, certificate %s", strings.TrimPrefix(tls.VersionName(state.Version), "TLS "), tls.CipherSuiteName(state.CipherSuite), map[bool]string{true: "verified", false: "not verified"}[s.verified]), time.Since(start))
	s.conn = tlsConn
	s.setText(tlsConn)
	if err := s.hello(ctx, cfg.HELO); err != nil {
		return s.setupError(bounce.StageHELO, err)
	}
	return nil
}

// setupError makes err temporary and about the session, keeping the
// classification of a reply such as 421 4.7.28 for the caller's backoff.
func (s *Session) setupError(stage bounce.Stage, err error) *Error {
	e := s.fail(stage, err)
	e.Temporary, e.Session = true, true
	return e
}

// hello sends EHLO and reads the extensions; any 5xx reply to EHLO falls
// back to HELO, with no extensions (RFC 5321 section 3.2 asks for it
// after "command not recognized").
func (s *Session) hello(ctx context.Context, name string) error {
	_, msg, err := s.cmd(ctx, s.timeouts.CommandTimeout, 2, "EHLO %s", name)
	var te *textproto.Error
	if errors.As(err, &te) && te.Code >= 500 {
		s.ext = map[string]string{}
		_, _, err = s.cmd(ctx, s.timeouts.CommandTimeout, 2, "HELO %s", name)
		return err
	}
	if err != nil {
		return err
	}
	s.ext = map[string]string{}
	lines := strings.Split(msg, "\n")
	for _, line := range lines[1:] {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		s.ext[strings.ToUpper(k)] = v
	}
	return nil
}

// Host is the mail host the session serves.
func (s *Session) Host() string { return s.host }

// Remote is the address the session is connected to, as host:port.
func (s *Session) Remote() string { return s.remote }

// OfferedStartTLS reports whether the server's EHLO offered STARTTLS. It
// is false for a session dialed with TLSOff.
func (s *Session) OfferedStartTLS() bool { return s.offered }

// TLS is the state of the session's TLS connection, nil in clear text.
func (s *Session) TLS() *tls.ConnectionState { return s.state }

// Verified reports whether the server's certificate chain is valid for
// the host under the dialer's roots.
func (s *Session) Verified() bool { return s.verified }

// Extension reports whether the server offers the EHLO keyword ext and
// with which parameters.
func (s *Session) Extension(ext string) (string, bool) {
	v, ok := s.ext[strings.ToUpper(ext)]
	return v, ok
}

// Sent is how many messages the session delivered.
func (s *Session) Sent() int { return s.sent }

// Usable reports whether the session can take another transaction: false
// once the connection broke, a command timed out or Close ran.
func (s *Session) Usable() bool { return !s.broken }

// Result is what a server did with a message.
type Result struct {
	// Reply is the server's reply after the message.
	Reply Reply
	// Refused lists the recipients refused at RCPT, each with its error;
	// the message went to the others. Send returns it with an error as
	// well, when the error comes after RCPT: every recipient refused, a
	// refused DATA or message, or a broken session.
	Refused []Refusal
}

// Refusal is a recipient refused at RCPT.
type Refusal struct {
	To  string
	Err *Error
}

// refusedAll is the error of a message every recipient refused: the first
// temporary refusal, so the message is deferred while any recipient may
// still take it, else the last.
func refusedAll(refused []Refusal) *Error {
	for _, r := range refused {
		if r.Err.Temporary {
			return r.Err
		}
	}
	return refused[len(refused)-1].Err
}

var queuedAs = regexp.MustCompile(`(?i)\bqueued as ([A-Za-z0-9._-]+)`)

// Send runs one transaction. Once the server answered DATA, the message
// and its reply run under DataTimeout alone, whatever ctx does: cutting
// them could leave a message the server accepted without its reply.
// It returns an *Error when the server took
// the message for no recipient: a refused MAIL, every recipient refused
// (the first temporary refusal, else the last), a refused DATA or a
// refused message; a Raw with a bare CR is refused before MAIL
// (ErrBareCR), permanent. After a failure with a reply other than 421,
// Reset readies the session for the next message; a 421 or a failed
// connection breaks the session; a message Send refuses itself
// (ErrAddress, ErrBareCR, ErrTooLarge, ErrSMTPUTF8) sends nothing and
// leaves the session as it was.
func (s *Session) Send(ctx context.Context, m Message) (Result, error) {
	if s.broken {
		return Result{}, &Error{Stage: bounce.StageMAIL, Reply: Reply{Remote: s.remote}, Temporary: true, Session: true, Err: ErrClosed}
	}
	if len(m.To) == 0 {
		return Result{}, &Error{Stage: bounce.StageRCPT, Err: fmt.Errorf("%w: no recipient", ErrAddress)}
	}
	for _, a := range append([]string{m.From}, m.To...) {
		if strings.ContainsAny(a, "\r\n<> \t") || strings.ContainsFunc(a, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return Result{}, &Error{Stage: bounce.StageMAIL, Err: fmt.Errorf("%w: %q", ErrAddress, a)}
		}
	}
	if i := bareCR(m.Raw); i >= 0 {
		return Result{}, &Error{Stage: bounce.StageMessage, Err: fmt.Errorf("%w at byte %d", ErrBareCR, i)}
	}
	mail := "MAIL FROM:<" + m.From + ">"
	if size, ok := s.ext["SIZE"]; ok {
		octets := wireSize(m.Raw)
		if limit, err := strconv.Atoi(size); err == nil && limit > 0 && octets > limit {
			e := replyError(bounce.StageMAIL, 552, fmt.Sprintf("5.3.4 the message is %d bytes and %s accepts %d", octets, s.host, limit), s.remote, ErrTooLarge)
			return Result{}, e
		}
		mail += " SIZE=" + strconv.Itoa(octets)
	}
	if _, ok := s.ext["8BITMIME"]; ok && !ascii(m.Raw) {
		mail += " BODY=8BITMIME"
	}
	if !ascii([]byte(m.From + strings.Join(m.To, ""))) {
		if _, ok := s.ext["SMTPUTF8"]; !ok {
			code := 553
			if !ascii([]byte(m.From)) {
				code = 550
			}
			return Result{}, replyError(bounce.StageMAIL, code, "5.6.7 "+s.host+" does not offer SMTPUTF8", s.remote, ErrSMTPUTF8)
		}
		mail += " SMTPUTF8"
	}
	if _, _, err := s.cmd(ctx, s.timeouts.CommandTimeout, 2, "%s", mail); err != nil {
		return Result{}, s.fail(bounce.StageMAIL, err)
	}
	var res Result
	for _, rcpt := range m.To {
		_, _, err := s.cmd(ctx, s.timeouts.CommandTimeout, 2, "RCPT TO:<%s>", rcpt)
		if err == nil {
			continue
		}
		e := s.fail(bounce.StageRCPT, err)
		if s.broken {
			return res, e
		}
		res.Refused = append(res.Refused, Refusal{To: rcpt, Err: e})
	}
	if len(res.Refused) == len(m.To) {
		return res, refusedAll(res.Refused)
	}
	if _, _, err := s.cmd(ctx, s.timeouts.CommandTimeout, 354, "DATA"); err != nil {
		return res, s.fail(bounce.StageDATA, err)
	}
	ctx = context.WithoutCancel(ctx)
	stop := s.deadline(ctx, s.timeouts.DataTimeout)
	start := time.Now()
	w := s.text.DotWriter()
	_, err := w.Write(m.Raw)
	if err != nil {
		stop()
		return res, s.fail(bounce.StageMessage, err)
	}
	err = w.Close()
	stop()
	s.line("C", fmt.Sprintf("<message, %d bytes>", len(m.Raw)), time.Since(start))
	if err != nil {
		return res, s.unconfirmed(err)
	}
	code, msg, err := s.read(ctx, s.timeouts.DataTimeout, 2)
	if err != nil {
		var te *textproto.Error
		if errors.As(err, &te) {
			return res, s.fail(bounce.StageMessage, err)
		}
		return res, s.unconfirmed(err)
	}
	res.Reply = replyOf(code, msg, s.remote)
	if mm := queuedAs.FindStringSubmatch(msg); mm != nil {
		res.Reply.QueueID = mm[1]
	}
	s.sent++
	return res, nil
}

// Reset ends an unfinished transaction with RSET, so the session can take
// the next message. A failed RSET breaks the session.
func (s *Session) Reset(ctx context.Context) error {
	if s.broken {
		return &Error{Stage: bounce.StageMAIL, Reply: Reply{Remote: s.remote}, Temporary: true, Session: true, Err: ErrClosed}
	}
	if _, _, err := s.cmd(ctx, s.timeouts.CommandTimeout, 2, "RSET"); err != nil {
		s.broken = true
		e := s.fail(bounce.StageMAIL, err)
		e.Temporary, e.Session = true, true
		return e
	}
	return nil
}

// Close ends the session with QUIT, bounded by the command timeout, and
// closes the connection.
func (s *Session) Close() error {
	if !s.broken {
		ctx, cancel := context.WithTimeout(context.Background(), s.timeouts.CommandTimeout)
		_, _, _ = s.cmd(ctx, s.timeouts.CommandTimeout, 2, "QUIT")
		cancel()
	}
	s.broken = true
	return s.conn.Close()
}

// fail maps a failed command at stage: a reply becomes a classified
// *Error, and a 421 breaks the session, since the server closes it (RFC
// 5321 section 3.8); anything else (a timeout, a closed connection)
// breaks the session and is temporary.
func (s *Session) fail(stage bounce.Stage, err error) *Error {
	var te *textproto.Error
	if errors.As(err, &te) {
		if te.Code == 421 {
			s.broken = true
		}
		return replyError(stage, te.Code, te.Msg, s.remote, err)
	}
	s.broken = true
	return &Error{Stage: stage, Reply: Reply{Remote: s.remote}, Temporary: true, Session: true, Err: err}
}

// unconfirmed breaks the session after a failure without a reply once
// the end of data may have reached the server.
func (s *Session) unconfirmed(err error) *Error {
	s.broken = true
	return &Error{Stage: bounce.StageMessage, Reply: Reply{Remote: s.remote}, Temporary: true, Err: fmt.Errorf("%w: %w", ErrUnconfirmed, err)}
}

func (s *Session) cmd(ctx context.Context, timeout time.Duration, expect int, format string, args ...any) (int, string, error) {
	stop := s.deadline(ctx, timeout)
	defer stop()
	start := time.Now()
	line := fmt.Sprintf(format, args...)
	if err := s.text.PrintfLine("%s", line); err != nil {
		s.line("C", line, time.Since(start))
		return 0, "", err
	}
	s.line("C", line, 0)
	s.start()
	code, msg, err := s.response(expect)
	s.reply(code, msg, err, time.Since(start))
	return code, msg, err
}

func (s *Session) read(ctx context.Context, timeout time.Duration, expect int) (int, string, error) {
	stop := s.deadline(ctx, timeout)
	defer stop()
	start := time.Now()
	s.start()
	code, msg, err := s.response(expect)
	s.reply(code, msg, err, time.Since(start))
	return code, msg, err
}

// response reads one reply, its continuation lines included, and checks
// its code against expect: one digit is the class (2 for 2yz), since a
// client acts on the first digit alone, and three digits the code. A line
// may be the code with no text (RFC 5321 section 4.2). Any other reply is
// a *textproto.Error.
func (s *Session) response(expect int) (int, string, error) {
	var code int
	var text []string
	for more := true; more; {
		line, err := s.text.ReadLine()
		if err != nil {
			return 0, "", err
		}
		if len(line) < 3 || len(line) > 3 && line[3] != ' ' && line[3] != '-' {
			return 0, "", textproto.ProtocolError("short response: " + line)
		}
		code, err = strconv.Atoi(line[:3])
		if err != nil || code < 100 {
			return 0, "", textproto.ProtocolError("invalid response code: " + line)
		}
		more = len(line) > 3 && line[3] == '-'
		text = append(text, strings.TrimPrefix(line[3:], line[3:min(4, len(line))]))
	}
	msg := strings.Join(text, "\n")
	if expect < 10 && code/100 != expect || expect >= 10 && code != expect {
		return code, msg, &textproto.Error{Code: code, Msg: msg}
	}
	return code, msg, nil
}

// deadline bounds the next step by timeout and ends it when ctx is done;
// the returned function lifts both.
func (s *Session) deadline(ctx context.Context, timeout time.Duration) func() {
	at := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(at) {
		at = d
	}
	_ = s.conn.SetDeadline(at)
	stop := context.AfterFunc(ctx, func() { _ = s.conn.SetDeadline(time.Now()) })
	return func() {
		stop()
		_ = s.conn.SetDeadline(time.Time{})
	}
}

func (s *Session) line(from, text string, took time.Duration) {
	if s.trace != nil {
		s.trace(from, text, took)
	}
}

func (s *Session) reply(code int, msg string, err error, took time.Duration) {
	var te *textproto.Error
	switch {
	case err == nil:
		s.line("S", strconv.Itoa(code)+" "+msg, took)
	case errors.As(err, &te):
		s.line("S", strconv.Itoa(te.Code)+" "+te.Msg, took)
	default:
		s.line("S", err.Error(), took)
	}
}

// Verify checks the server's certificate chain in state for host against
// roots, or the system's roots when nil.
func Verify(state tls.ConnectionState, host string, roots *x509.CertPool) error {
	if len(state.PeerCertificates) == 0 {
		return errors.New("carrier: the server sent no certificate")
	}
	inter := x509.NewCertPool()
	for _, c := range state.PeerCertificates[1:] {
		inter.AddCert(c)
	}
	_, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{DNSName: host, Intermediates: inter, Roots: roots})
	return err
}

// bareCR returns the offset of the first CR in b not followed by LF, or
// -1.
func bareCR(b []byte) int {
	for i, c := range b {
		if c == '\r' && (i+1 == len(b) || b[i+1] != '\n') {
			return i
		}
	}
	return -1
}

// wireSize is the size of raw as DATA sends it, which the SIZE parameter
// declares (RFC 1870 section 6): each bare LF as CRLF and a final CRLF
// when raw lacks one, without the doubled dots.
func wireSize(raw []byte) int {
	n := len(raw)
	for i, c := range raw {
		if c == '\n' && (i == 0 || raw[i-1] != '\r') {
			n++
		}
	}
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		n += 2
	}
	return n
}

func ascii(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}
