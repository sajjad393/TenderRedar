package notify

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"net/textproto"
	"sort"
	"strings"
	"time"
)

// Sender delivers a Message. The SMTP implementation is below; tests use the
// recorder in sender_test.go, and the worker falls back to a no-op sender that
// says so loudly rather than pretending mail went out.
type Sender interface {
	Send(ctx context.Context, msg Message) (providerID string, err error)
	Describe() string
	// Enabled reports whether this sender can actually deliver. A disabled
	// sender must never be asked to send: marking a delivery "sent" because a
	// no-op said so is how an operator loses a day of alerts without noticing.
	Enabled() bool
}

// SMTPConfig is everything needed to reach a mail server.
//
// The zero-auth case is the point: Mailpit and a local postfix accept mail with
// no credentials at all, and requiring SMTP_USERNAME would make local
// development impossible.
type SMTPConfig struct {
	Addr     string // host:port
	From     string // envelope + header From
	FromName string
	Username string
	Password string
	// ImplicitTLS is port 465 (TLS from the first byte). StartTLS is port 587.
	ImplicitTLS bool
	RequireTLS  bool // refuse to send in the clear (production)
	Timeout     time.Duration
}

// Validate catches the misconfigurations that otherwise only show up as
// "messages silently never arrive".
func (c SMTPConfig) Validate() error {
	if strings.TrimSpace(c.Addr) == "" {
		return errors.New("SMTP address is empty")
	}
	if _, _, err := net.SplitHostPort(c.Addr); err != nil {
		return fmt.Errorf("SMTP address %q is not host:port", c.Addr)
	}
	if strings.TrimSpace(c.From) == "" {
		return errors.New("SMTP from address is empty")
	}
	if (c.Username == "") != (c.Password == "") {
		return errors.New("SMTP username and password must be set together")
	}
	return nil
}

// SMTPSender talks SMTP. It is deliberately small: one connection per message,
// no pooling, because a digest run sends tens of messages once a day and a
// broken pool is a much worse bug than an extra TLS handshake.
type SMTPSender struct {
	cfg SMTPConfig
}

// NewSMTPSender validates the config and returns a sender.
func NewSMTPSender(cfg SMTPConfig) (*SMTPSender, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	return &SMTPSender{cfg: cfg}, nil
}

func (s *SMTPSender) Enabled() bool { return true }

func (s *SMTPSender) Describe() string {
	tls := "none"
	switch {
	case s.cfg.ImplicitTLS:
		tls = "implicit"
	case s.cfg.RequireTLS:
		tls = "starttls-required"
	default:
		tls = "starttls-if-offered"
	}
	return fmt.Sprintf("smtp %s (from %s, tls %s)", s.cfg.Addr, s.cfg.From, tls)
}

// Send opens a connection, delivers one message and closes.
func (s *SMTPSender) Send(ctx context.Context, msg Message) (string, error) {
	if strings.TrimSpace(msg.To) == "" {
		return "", ErrNoRecipient
	}

	dialer := &net.Dialer{Timeout: s.cfg.Timeout}
	host, _, _ := net.SplitHostPort(s.cfg.Addr)

	var conn net.Conn
	var err error
	if s.cfg.ImplicitTLS {
		conn, err = tls.DialWithDialer(dialer, "tcp", s.cfg.Addr, &tls.Config{
			ServerName: host, MinVersion: tls.VersionTLS12,
		})
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", s.cfg.Addr)
	}
	if err != nil {
		return "", fmt.Errorf("smtp dial %s: %w", s.cfg.Addr, err)
	}
	defer conn.Close()

	// The context has to bound the whole conversation, not just the dial: a
	// server that accepts the connection and then stalls would otherwise hold
	// the worker forever.
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(s.cfg.Timeout))
	}

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return "", fmt.Errorf("smtp handshake: %w", err)
	}
	defer func() { _ = client.Close() }()

	if err := client.Hello("tenderradar.pk"); err != nil {
		return "", fmt.Errorf("smtp helo: %w", err)
	}

	if !s.cfg.ImplicitTLS {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
				return "", fmt.Errorf("smtp starttls: %w", err)
			}
		} else if s.cfg.RequireTLS {
			return "", errors.New("smtp server does not offer STARTTLS and RequireTLS is set")
		}
	}

	if s.cfg.Username != "" {
		if ok, _ := client.Extension("AUTH"); !ok {
			return "", errors.New("smtp server does not offer AUTH but credentials were given")
		}
		if err := client.Auth(smtp.PlainAuth("", s.cfg.Username, s.cfg.Password, host)); err != nil {
			return "", fmt.Errorf("smtp auth: %w", err)
		}
	}

	if err := client.Mail(s.cfg.From); err != nil {
		return "", fmt.Errorf("smtp mail from: %w", err)
	}
	if err := client.Rcpt(msg.To); err != nil {
		return "", fmt.Errorf("smtp rcpt to: %w", err)
	}
	wc, err := client.Data()
	if err != nil {
		return "", fmt.Errorf("smtp data: %w", err)
	}
	body, err := buildMIME(s.cfg, msg)
	if err != nil {
		return "", err
	}
	if _, err := wc.Write(body); err != nil {
		return "", fmt.Errorf("smtp write: %w", err)
	}
	if err := wc.Close(); err != nil {
		return "", fmt.Errorf("smtp close data: %w", err)
	}
	if err := client.Quit(); err != nil {
		// Some servers close first; the message is already accepted, so this is
		// not a send failure.
		var tpErr *textproto.Error
		if !errors.As(err, &tpErr) {
			return "", nil
		}
	}
	// No provider id from raw SMTP; the Message-ID we generated is the handle.
	return messageID(msg, s.cfg.From), nil
}

// NoopSender is what the worker uses when SMTP is not configured. It records
// nothing and never errors, but Describe() makes the absence obvious in logs so
// "alerts are on" is never assumed.
type NoopSender struct{}

func (NoopSender) Send(context.Context, Message) (string, error) {
	return "", ErrNoTransport
}
func (NoopSender) Describe() string { return "noop (mail is NOT being sent)" }
func (NoopSender) Enabled() bool    { return false }

// ErrNoTransport means no mail server was configured. Deliveries stay queued
// rather than failing, so turning SMTP on later sends what was missed.
var ErrNoTransport = errors.New("no mail transport configured")

func messageID(msg Message, from string) string {
	domain := "tenderradar.pk"
	if i := strings.LastIndex(from, "@"); i > 0 {
		domain = from[i+1:]
	}
	return fmt.Sprintf("<%x.%d@%s>", hash64(msg.To+msg.Subject), time.Now().UnixNano(), domain)
}

func hash64(s string) uint64 {
	var h uint64 = 1469598103934665603
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

// buildMIME assembles a multipart/alternative message: text first, HTML second,
// which is the order clients expect when they pick the richest part they can
// render.
func buildMIME(cfg SMTPConfig, msg Message) ([]byte, error) {
	if strings.TrimSpace(msg.To) == "" {
		return nil, ErrNoRecipient
	}
	from := cfg.From
	if cfg.FromName != "" {
		from = mime.QEncoding.Encode("utf-8", cfg.FromName) + " <" + cfg.From + ">"
	}

	var b strings.Builder
	writeHeader := func(k, v string) {
		b.WriteString(k + ": " + v + "\r\n")
	}
	writeHeader("From", from)
	writeHeader("To", msg.To)
	writeHeader("Subject", mime.QEncoding.Encode("utf-8", msg.Subject))
	writeHeader("Date", time.Now().UTC().Format(time.RFC1123Z))
	writeHeader("Message-ID", messageID(msg, cfg.From))
	writeHeader("MIME-Version", "1.0")

	// Deterministic header order keeps tests stable and diffs readable.
	keys := make([]string, 0, len(msg.Headers))
	for k := range msg.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		writeHeader(k, msg.Headers[k])
	}

	const boundary = "tr-digest-boundary-7f3a"
	writeHeader("Content-Type", `multipart/alternative; boundary="`+boundary+`"`)
	b.WriteString("\r\n")

	part := func(contentType, body string) {
		b.WriteString("--" + boundary + "\r\n")
		b.WriteString("Content-Type: " + contentType + "\r\n")
		b.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
		qp := quotedprintable.NewWriter(&b)
		_, _ = qp.Write([]byte(body))
		_ = qp.Close()
		b.WriteString("\r\n")
	}

	text := msg.Text
	if strings.TrimSpace(text) == "" {
		text = stripTags(msg.HTML)
	}
	part(`text/plain; charset="utf-8"`, text)
	part(`text/html; charset="utf-8"`, msg.HTML)
	b.WriteString("--" + boundary + "--\r\n")

	return []byte(b.String()), nil
}

// stripTags is the last-resort text body: crude on purpose, because a missing
// text part is much worse than an ugly one.
func stripTags(html string) string {
	var out strings.Builder
	depth := 0
	scanner := bufio.NewScanner(strings.NewReader(html))
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		line := scanner.Text()
		for i := 0; i < len(line); i++ {
			switch {
			case line[i] == '<':
				depth++
			case line[i] == '>':
				if depth > 0 {
					depth--
				}
			case depth == 0:
				out.WriteByte(line[i])
			}
		}
		out.WriteByte('\n')
	}
	return strings.TrimSpace(out.String())
}

// ensure multipart is referenced (it is used by tests in this package for
// parsing what we produce).
var _ = multipart.NewWriter
