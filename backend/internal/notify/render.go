package notify

import (
	"bytes"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"strings"
	texttemplate "text/template"
	"time"
)

// Message is a rendered email, ready for a Sender.
type Message struct {
	To      string
	Subject string
	HTML    string
	Text    string
	// Headers carries extra headers, used for List-Unsubscribe.
	Headers map[string]string
}

// RenderInput is everything the templates need.
type RenderInput struct {
	FullName    string
	Email       string
	Matches     []Match
	Window      Window
	Unsubscribe string // absolute URL
	BaseURL     string
	Now         time.Time
	Loc         *time.Location
	// Total is the number of matches before the display cap, so the email can
	// say "showing 25 of 61" instead of quietly truncating.
	Total int
}

// SubjectFor names the digest after what it is: a count and a date, no hype.
func SubjectFor(in RenderInput) string {
	n := in.Total
	if n == 0 {
		n = len(in.Matches)
	}
	switch {
	case n == 1:
		return "1 new tender matching your alerts — TenderRadar"
	default:
		return fmt.Sprintf("%d new tenders matching your alerts — TenderRadar", n)
	}
}

// Render produces the HTML and plain-text bodies.
//
// Both are generated from the same data, and the text version is a real
// alternative rather than a stripped tag soup: a plain-text client is what a
// government mail server will actually hand its user.
func Render(in RenderInput) (Message, error) {
	if in.Loc == nil {
		in.Loc = time.UTC
	}
	if in.Now.IsZero() {
		in.Now = time.Now()
	}
	if in.Total == 0 {
		in.Total = len(in.Matches)
	}

	var htmlBuf, textBuf bytes.Buffer
	if err := htmlTmpl.Execute(&htmlBuf, in); err != nil {
		return Message{}, fmt.Errorf("render html: %w", err)
	}
	if err := textTmpl.Execute(&textBuf, in); err != nil {
		return Message{}, fmt.Errorf("render text: %w", err)
	}

	msg := Message{
		To:      in.Email,
		Subject: SubjectFor(in),
		HTML:    htmlBuf.String(),
		Text:    textBuf.String(),
		// One-click unsubscribe (RFC 8058) plus the mailto fallback. Providers
		// that honour it show their own button, which is the difference between
		// "unsubscribe" and "mark as spam".
		Headers: map[string]string{
			"List-Unsubscribe":      "<" + in.Unsubscribe + ">",
			"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
		},
	}
	return msg, nil
}

// The same helpers feed both renderers. html/template escapes every value it
// prints; these functions only format, they never inject markup.
// formatDate accepts both time.Time and *time.Time: the digest window is a
// value and a deadline is a pointer (a notice may not state one), and the
// template should not have to care which it was handed.
func formatDate(v any, loc *time.Location) string {
	t := asTime(v)
	if t == nil {
		return "—"
	}
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format("Mon 2 Jan 2006")
}

func asTime(v any) *time.Time {
	switch got := v.(type) {
	case time.Time:
		return &got
	case *time.Time:
		return got
	case nil:
		return nil
	default:
		return nil
	}
}

func formatClosing(v any, loc *time.Location) string {
	t := asTime(v)
	if t == nil {
		return "deadline not stated"
	}
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format("Mon 2 Jan 2006, 15:04") + " PKT"
}

// daysLeft is the number that makes a deadline actionable.
func daysLeft(v any, now time.Time) string {
	t := asTime(v)
	if t == nil {
		return ""
	}
	d := int(t.Sub(now).Hours() / 24)
	switch {
	case d < 0:
		return "closed"
	case d == 0:
		return "closes today"
	case d == 1:
		return "closes tomorrow"
	default:
		return fmt.Sprintf("%d days left", d)
	}
}

func tenderLink(base, slug string) string {
	return strings.TrimRight(base, "/") + "/tenders/" + slug
}

var htmlFuncs = htmltemplate.FuncMap{
	"date":     formatDate,
	"closing":  formatClosing,
	"daysLeft": daysLeft,
	"link":     tenderLink,
}

var textFuncs = texttemplate.FuncMap{
	"date":     formatDate,
	"closing":  formatClosing,
	"daysLeft": daysLeft,
	"link":     tenderLink,
}

var htmlTmpl = htmltemplate.Must(htmltemplate.New("digest.html").Funcs(htmlFuncs).Parse(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.Total}} new tenders</title></head>
<body style="margin:0;padding:0;background:#f4f5f7;font-family:-apple-system,Segoe UI,Roboto,Helvetica,Arial,sans-serif;color:#1a1a1a;">
<div style="max-width:640px;margin:0 auto;padding:24px 16px;">

  <div style="padding:0 0 16px;border-bottom:2px solid #0f4c81;">
    <div style="font-size:20px;font-weight:700;color:#0f4c81;">TenderRadar</div>
    <div style="font-size:12px;color:#666;letter-spacing:.04em;text-transform:uppercase;">Islamabad &amp; Rawalpindi procurement</div>
  </div>

  <p style="font-size:15px;line-height:1.5;margin:20px 0 4px;">
    {{if .FullName}}Hello {{.FullName}},{{else}}Hello,{{end}}
  </p>
  <p style="font-size:15px;line-height:1.5;margin:0 0 20px;color:#444;">
    {{.Total}} notice{{if ne .Total 1}}s{{end}} published since {{date .Window.Start .Loc}} match{{if eq .Total 1}}es{{end}} your saved alerts.
  </p>

  {{if gt .Total (len .Matches)}}
  <p style="font-size:13px;color:#8a6d00;background:#fff8e1;border:1px solid #ffe082;padding:8px 12px;margin:0 0 16px;">
    Showing the newest {{len .Matches}} of {{.Total}} — search the site for the rest.
  </p>
  {{end}}

  {{range .Matches}}
  <div style="background:#fff;border:1px solid #e3e6ea;border-radius:8px;padding:14px 16px;margin:0 0 12px;">
    <div style="font-size:11px;color:#777;letter-spacing:.03em;text-transform:uppercase;margin-bottom:4px;">
      {{.PublicCode}}{{if .Saved}} · saved by you{{end}}
    </div>
    <a href="{{link $.BaseURL .Slug}}" style="font-size:16px;line-height:1.35;color:#0f4c81;text-decoration:none;font-weight:600;">{{.Title}}</a>
    <div style="font-size:13px;color:#444;margin-top:6px;">
      {{.Organization}} · HQ {{.HQCity}}{{if .Location}} · work in {{.Location}}{{end}}
    </div>
    <div style="font-size:13px;margin-top:6px;color:{{if .Saved}}#b23b00{{else}}#333{{end}};font-weight:600;">
      {{closing .ClosingDate $.Loc}} · {{daysLeft .ClosingDate $.Now}}
    </div>
  </div>
  {{end}}

  <p style="margin:22px 0 8px;">
    <a href="{{.BaseURL}}/tenders" style="display:inline-block;background:#0f4c81;color:#fff;padding:11px 18px;border-radius:6px;text-decoration:none;font-size:14px;font-weight:600;">Browse all tenders</a>
  </p>

  <div style="margin-top:26px;padding-top:14px;border-top:1px solid #dcdfe3;font-size:11px;line-height:1.6;color:#6b7280;">
    <p style="margin:0 0 6px;">TenderRadar is an independent procurement discovery service and is not affiliated with PPRA or any government agency. Always verify notices, corrigenda and submission requirements on the official portal before bidding.</p>
    <p style="margin:0 0 6px;">You are receiving this because you asked for tender alerts at {{.Email}}.</p>
    <p style="margin:0;">
      <a href="{{.Unsubscribe}}" style="color:#6b7280;">Unsubscribe</a> ·
      <a href="{{.BaseURL}}/alerts" style="color:#6b7280;">Change your alerts</a>
    </p>
  </div>
</div>
</body>
</html>
`))

var textTmpl = texttemplate.Must(texttemplate.New("digest.txt").Funcs(textFuncs).Parse(`TENDER RADAR — Islamabad & Rawalpindi procurement
================================================

{{if .FullName}}Hello {{.FullName}},{{else}}Hello,{{end}}

{{.Total}} notice{{if ne .Total 1}}s{{end}} published since {{date .Window.Start .Loc}} match your saved alerts.
{{if gt .Total (len .Matches)}}
(Showing the newest {{len .Matches}} of {{.Total}} — search the site for the rest.)
{{end}}
{{range .Matches}}
------------------------------------------------------------
{{.PublicCode}}{{if .Saved}} [saved by you]{{end}}
{{.Title}}
{{.Organization}} — HQ {{.HQCity}}{{if .Location}} — work in {{.Location}}{{end}}
Deadline: {{closing .ClosingDate $.Loc}}{{with daysLeft .ClosingDate $.Now}} ({{.}}){{end}}
{{link $.BaseURL .Slug}}
{{end}}
------------------------------------------------------------

Browse all tenders: {{.BaseURL}}/tenders

TenderRadar is an independent procurement discovery service and is not
affiliated with PPRA or any government agency. Always verify notices,
corrigenda and submission requirements on the official portal before bidding.

You are receiving this because you asked for tender alerts at {{.Email}}.
Unsubscribe: {{.Unsubscribe}}
Change your alerts: {{.BaseURL}}/alerts
`))

// ErrNoRecipient guards the one mistake an email system must never make.
var ErrNoRecipient = errors.New("message has no recipient")

// RenderPasswordReset renders the one mail the product sends outside the digest
// cycle. It is deliberately plain: a reset mail is read once, often on a phone,
// and the only thing that matters is that the link is unmistakable and the
// expiry is stated.
func RenderPasswordReset(fullName, link string, ttl time.Duration, now time.Time) Message {
	name := strings.TrimSpace(fullName)
	if name == "" {
		name = "there"
	}
	minutes := int(ttl.Minutes())

	var hb, tb bytes.Buffer
	fmt.Fprintf(&hb, `<!doctype html><html><body style="margin:0;padding:24px;background:#f6f7f9;font-family:system-ui,-apple-system,Segoe UI,Roboto,sans-serif;color:#1c1f23">
<table role="presentation" width="100%%" cellpadding="0" cellspacing="0"><tr><td align="center">
<table role="presentation" width="560" cellpadding="0" cellspacing="0" style="background:#ffffff;border:1px solid #e3e6ea;border-radius:10px">
<tr><td style="padding:28px 28px 8px">
<h1 style="margin:0 0 12px;font-size:20px">Reset your TenderRadar password</h1>
<p style="margin:0 0 16px;line-height:1.5">Hello %s, we received a request to reset the password for this address. This link works once and expires in %d minutes.</p>
<p style="margin:0 0 20px"><a href="%s" style="display:inline-block;background:#0b5fff;color:#ffffff;text-decoration:none;padding:12px 20px;border-radius:8px;font-weight:600">Choose a new password</a></p>
<p style="margin:0 0 8px;line-height:1.5;font-size:13px;color:#5b6470">If the button does not work, open this address:</p>
<p style="margin:0 0 20px;font-size:13px;word-break:break-all"><a href="%s" style="color:#0b5fff">%s</a></p>
<p style="margin:0 0 24px;line-height:1.5;font-size:13px;color:#5b6470">If you did not ask for this, ignore this email — your password stays as it is.</p>
</td></tr></table>
<p style="font-size:12px;color:#8a929c;margin:16px 0 0">TenderRadar · Islamabad &amp; Rawalpindi public procurement</p>
</td></tr></table></body></html>`, htmltemplate.HTMLEscapeString(name), minutes, link, link, link)

	fmt.Fprintf(&tb, `Reset your TenderRadar password

Hello %s,

We received a request to reset the password for this address.
Open this link to choose a new one (it works once and expires in %d minutes):

%s

If you did not ask for this, ignore this email — your password stays as it is.
`, name, minutes, link)

	return Message{
		Subject: "Reset your TenderRadar password",
		HTML:    hb.String(),
		Text:    tb.String(),
	}
}
