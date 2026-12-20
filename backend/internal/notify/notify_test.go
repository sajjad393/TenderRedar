package notify

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorder captures what a Sender was asked to deliver, and can be told to fail.
type recorder struct {
	mu       sync.Mutex
	sent     []Message
	failWith error
	failFor  map[string]error
}

func (r *recorder) Describe() string { return "recorder" }
func (r *recorder) Enabled() bool    { return true }

func (r *recorder) Send(_ context.Context, msg Message) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err, ok := r.failFor[msg.To]; ok {
		return "", err
	}
	if r.failWith != nil {
		return "", r.failWith
	}
	r.sent = append(r.sent, msg)
	return fmt.Sprintf("<test-%d@tenderradar.pk>", len(r.sent)), nil
}

func (r *recorder) messages() []Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Message(nil), r.sent...)
}

// TestTokenSignAndVerify covers the credential that has to work from an email
// client with no session: correct round trip, tamper resistance, expiry.
func TestTokenSignAndVerify(t *testing.T) {
	signer := NewTokenSigner("a-secret-long-enough-to-matter-0123456789", time.Hour)
	const prefID = "3f1b6a52-0000-4000-8000-000000000001"

	token, err := signer.Sign(prefID)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if strings.Contains(token, prefID) {
		t.Fatalf("token leaks the raw preference id: %s", token)
	}

	got, err := signer.Verify(token)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got != prefID {
		t.Fatalf("round trip = %q, want %q", got, prefID)
	}

	// Any single-character change must fail: this is the whole security model.
	flipped := []byte(token)
	flipped[len(flipped)-2] ^= 0x01
	if _, err := signer.Verify(string(flipped)); err == nil {
		t.Fatal("a tampered token verified")
	}

	// A token signed with a different key must fail — otherwise rotating the
	// secret would not invalidate leaked links.
	other := NewTokenSigner("a-different-secret-0123456789abcdef", time.Hour)
	foreign, err := other.Sign(prefID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := signer.Verify(foreign); err == nil {
		t.Fatal("a token from another key verified")
	}

	if _, err := signer.Verify(""); err == nil {
		t.Fatal("empty token verified")
	}
	if _, err := signer.Verify("not-even-base64!!"); err == nil {
		t.Fatal("garbage token verified")
	}
}

func TestTokenExpires(t *testing.T) {
	signer := NewTokenSigner("a-secret-long-enough-to-matter-0123456789", time.Hour)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	signer.now = func() time.Time { return now }

	token, err := signer.Sign("pref-1")
	if err != nil {
		t.Fatal(err)
	}

	signer.now = func() time.Time { return now.Add(59 * time.Minute) }
	if _, err := signer.Verify(token); err != nil {
		t.Fatalf("token should still be valid: %v", err)
	}

	signer.now = func() time.Time { return now.Add(61 * time.Minute) }
	if _, err := signer.Verify(token); err == nil {
		t.Fatal("expired token verified")
	}
}

func TestTokenWithoutKeyFailsClosed(t *testing.T) {
	signer := NewTokenSigner("", time.Hour)
	if _, err := signer.Sign("pref-1"); err == nil {
		t.Fatal("signing without a key should fail")
	}
	if _, err := signer.Verify("anything"); err == nil {
		t.Fatal("verifying without a key should fail")
	}
}

// TestPeriodFor pins the window arithmetic. This is the idempotency key: if it
// drifts between runs, the unique index stops preventing duplicate digests.
func TestPeriodFor(t *testing.T) {
	pkt, err := time.LoadLocation("Asia/Karachi")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}

	cases := []struct {
		name      string
		cadence   Cadence
		now       time.Time
		wantStart time.Time
		wantEnd   time.Time
	}{
		{
			name:      "daily, before the send hour, covers the day before",
			cadence:   Daily,
			now:       time.Date(2026, 12, 19, 7, 30, 0, 0, pkt),
			wantStart: time.Date(2026, 12, 17, 9, 0, 0, 0, pkt),
			wantEnd:   time.Date(2026, 12, 18, 9, 0, 0, 0, pkt),
		},
		{
			name:      "daily, after the send hour, covers yesterday",
			cadence:   Daily,
			now:       time.Date(2026, 12, 19, 14, 0, 0, 0, pkt),
			wantStart: time.Date(2026, 12, 18, 9, 0, 0, 0, pkt),
			wantEnd:   time.Date(2026, 12, 19, 9, 0, 0, 0, pkt),
		},
		{
			// 2026-12-19 is a Saturday; the window must close on Monday the 14th.
			name:      "weekly closes on Monday morning",
			cadence:   Weekly,
			now:       time.Date(2026, 12, 19, 14, 0, 0, 0, pkt),
			wantStart: time.Date(2026, 12, 7, 9, 0, 0, 0, pkt),
			wantEnd:   time.Date(2026, 12, 14, 9, 0, 0, 0, pkt),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			win, ok := PeriodFor(tc.cadence, tc.now, pkt)
			if !ok {
				t.Fatalf("%s should be a valid cadence", tc.cadence)
			}
			if !win.Start.Equal(tc.wantStart) {
				t.Fatalf("start = %s, want %s", win.Start, tc.wantStart)
			}
			if !win.End.Equal(tc.wantEnd) {
				t.Fatalf("end = %s, want %s", win.End, tc.wantEnd)
			}
		})
	}

	// The same moment asked twice must give the same window, or the unique index
	// has nothing to protect.
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, pkt)
	a, _ := PeriodFor(Daily, now, pkt)
	b, _ := PeriodFor(Daily, now, pkt)
	if !a.Start.Equal(b.Start) || !a.End.Equal(b.End) {
		t.Fatal("PeriodFor is not deterministic")
	}

	if _, ok := PeriodFor(Cadence("hourly"), now, pkt); ok {
		t.Fatal("an unknown cadence should not produce a window")
	}
}

func TestQuietHours(t *testing.T) {
	pkt, _ := time.LoadLocation("Asia/Karachi")
	for _, tc := range []struct {
		hour int
		want bool
	}{
		{6, true}, {7, false}, {12, false}, {20, false}, {21, true}, {23, true},
	} {
		at := time.Date(2026, 12, 19, tc.hour, 0, 0, 0, pkt)
		if got := inQuietHours(at); got != tc.want {
			t.Fatalf("%02d:00 quiet = %v, want %v", tc.hour, got, tc.want)
		}
	}
}

func TestRenderHasBothPartsAndUnsubscribe(t *testing.T) {
	closing := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	msg, err := Render(RenderInput{
		FullName: "Ayesha Khan",
		Email:    "ayesha@example.pk",
		Matches: []Match{{
			PublicCode: "TR-000042", Slug: "tr-000042-water-tank",
			Title: "Construction of water tank <C-14>", Organization: "CDA",
			HQCity: "Islamabad", ClosingDate: &closing,
		}},
		Window:      Window{Start: closing.AddDate(0, 0, -7), End: closing},
		Unsubscribe: "https://tenderradar.pk/alerts/unsubscribe?token=abc",
		BaseURL:     "https://tenderradar.pk",
		Now:         closing.AddDate(0, 0, -1),
		Loc:         time.UTC,
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}

	if !strings.Contains(msg.HTML, "https://tenderradar.pk/tenders/tr-000042-water-tank") {
		t.Error("HTML has no tender link")
	}
	if !strings.Contains(msg.Text, "https://tenderradar.pk/tenders/tr-000042-water-tank") {
		t.Error("text part has no tender link")
	}
	if !strings.Contains(msg.Text, "Unsubscribe: https://tenderradar.pk/alerts/unsubscribe?token=abc") {
		t.Error("text part has no unsubscribe link")
	}
	if !strings.Contains(msg.HTML, "not affiliated with PPRA") {
		t.Error("the mandatory disclaimer is missing from the email")
	}
	if msg.Headers["List-Unsubscribe"] == "" {
		t.Error("List-Unsubscribe header missing")
	}
	if msg.Headers["List-Unsubscribe-Post"] != "List-Unsubscribe=One-Click" {
		t.Error("one-click unsubscribe header missing")
	}

	// html/template must escape the title: a tender title is attacker-influenced
	// data (it comes from a scraped portal) rendered into an email.
	if strings.Contains(msg.HTML, "<C-14>") {
		t.Error("HTML is not escaping the tender title")
	}
	if !strings.Contains(msg.HTML, "&lt;C-14&gt;") {
		t.Error("expected the title to be escaped, not dropped")
	}
	if !strings.Contains(msg.Subject, "1 new tender") {
		t.Errorf("subject = %q", msg.Subject)
	}
}

func TestRenderEmptyDigestStillSubjects(t *testing.T) {
	// A zero-match render is used by the test-digest button, so it must not panic
	// on a nil location or an empty match list.
	msg, err := Render(RenderInput{Email: "x@y.pk", BaseURL: "https://x.pk",
		Unsubscribe: "https://x.pk/u", Total: 0})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if msg.Text == "" || msg.HTML == "" {
		t.Fatal("empty digest produced an empty body")
	}
}

func TestBuildMIMEStructure(t *testing.T) {
	cfg := SMTPConfig{Addr: "localhost:1025", From: "alerts@tenderradar.pk", FromName: "TenderRadar Alerts"}
	body, err := buildMIME(cfg, Message{
		To:      "someone@example.pk",
		Subject: "2 new tenders — TenderRadar",
		Text:    "hello\r\nworld",
		HTML:    "<p>hello</p>",
	})
	if err != nil {
		t.Fatalf("buildMIME: %v", err)
	}
	raw := string(body)

	for _, want := range []string{
		"From: TenderRadar Alerts <alerts@tenderradar.pk>",
		"To: someone@example.pk",
		"MIME-Version: 1.0",
		"multipart/alternative",
		`text/plain; charset="utf-8"`,
		`text/html; charset="utf-8"`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("MIME body missing %q", want)
		}
	}
	// A bare LF in a header is how header injection starts.
	head, _, _ := strings.Cut(raw, "\r\n\r\n")
	for _, line := range strings.Split(head, "\r\n") {
		if strings.ContainsAny(line, "\n") {
			t.Fatalf("header contains a bare newline: %q", line)
		}
	}
}

func TestBuildMIMERejectsNoRecipient(t *testing.T) {
	_, err := buildMIME(SMTPConfig{From: "a@b.pk"}, Message{Subject: "x", HTML: "<p>x</p>"})
	if err != ErrNoRecipient {
		t.Fatalf("err = %v, want ErrNoRecipient", err)
	}
}

func TestSMTPConfigValidate(t *testing.T) {
	bad := []SMTPConfig{
		{From: "a@b.pk"},                                        // no addr
		{Addr: "localhost", From: "a@b.pk"},                     // not host:port
		{Addr: "localhost:1025"},                                // no from
		{Addr: "localhost:1025", From: "a@b.pk", Username: "u"}, // half credentials
	}
	for i, cfg := range bad {
		if err := cfg.Validate(); err == nil {
			t.Errorf("case %d: expected a validation error", i)
		}
	}
	if err := (SMTPConfig{Addr: "mailpit:1025", From: "a@b.pk"}).Validate(); err != nil {
		t.Fatalf("a plain local server should validate: %v", err)
	}
}

// TestSMTPSenderTalksToARealServer runs a minimal SMTP dialogue by hand so the
// sender is exercised without a mail server. It is the only test here that
// crosses a socket, and it catches protocol mistakes a mock cannot.
func TestSMTPSenderTalksToARealServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	got := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		tp := textproto.NewConn(conn)
		reply := func(line string) { _ = tp.PrintfLine("%s", line) }

		reply("220 test ESMTP")
		_, _ = tp.ReadLine()
		reply("250-hello")
		reply("250 SIZE 10240000")

		cmd, _ := tp.ReadLine()
		if strings.HasPrefix(cmd, "MAIL FROM:") {
			reply("250 ok")
			_, _ = tp.ReadLine()
			reply("250 ok")
			_, _ = tp.ReadLine() // DATA
			reply("354 send it")

			var body strings.Builder
			for {
				line, err := tp.ReadLine()
				if err != nil {
					break
				}
				if line == "." {
					break
				}
				body.WriteString(line + "\n")
			}
			got <- body.String()
			reply("250 queued")
			_, _ = tp.ReadLine() // QUIT
			reply("221 bye")
		}
	}()

	sender, err := NewSMTPSender(SMTPConfig{
		Addr: ln.Addr().String(), From: "alerts@tenderradar.pk", Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	id, err := sender.Send(context.Background(), Message{
		To: "buyer@example.pk", Subject: "1 new tender matching your alerts",
		Text: "plain body", HTML: "<p>html body</p>",
		Headers: map[string]string{"List-Unsubscribe": "<https://x.pk/u>"},
	})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if id == "" {
		t.Error("no provider id returned")
	}

	select {
	case body := <-got:
		for _, want := range []string{"Subject:", "buyer@example.pk", "plain body", "html body", "List-Unsubscribe"} {
			if !strings.Contains(body, want) {
				t.Errorf("delivered message missing %q", want)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server never received a message")
	}
}

func TestIsPermanent(t *testing.T) {
	permanent := []string{
		"550 5.1.1 no such user",
		"recipient address rejected: mailbox unavailable",
	}
	for _, msg := range permanent {
		if !isPermanent(fmt.Errorf("%s", msg)) {
			t.Errorf("%q should be permanent", msg)
		}
	}
	transient := []string{
		"connection reset by peer",
		"451 4.3.0 try again later",
		"i/o timeout",
	}
	for _, msg := range transient {
		if isPermanent(fmt.Errorf("%s", msg)) {
			t.Errorf("%q should be retryable", msg)
		}
	}
}

// TestRecorderBasics keeps the test double honest: if recorder stopped recording
// every delivery test below would pass vacuously.
func TestRecorderBasics(t *testing.T) {
	r := &recorder{}
	if _, err := r.Send(context.Background(), Message{To: "a@b.pk"}); err != nil {
		t.Fatal(err)
	}
	if len(r.messages()) != 1 {
		t.Fatal("recorder did not record")
	}
	r.failWith = fmt.Errorf("smtp is down")
	if _, err := r.Send(context.Background(), Message{To: "a@b.pk"}); err == nil {
		t.Fatal("recorder ignored failWith")
	}
}

var _ = bufio.NewReader
