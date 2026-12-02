// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package mail

import (
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCheckAddress(t *testing.T) {
	for in, want := range map[string]string{
		"ann@example.com":     "ann@example.com",
		" Ann@Example.COM ":   "Ann@example.com",
		"a.b+c@sub.example.d": "a.b+c@sub.example.d",
	} {
		got, err := CheckAddress(in)
		if err != nil || got != want {
			t.Errorf("CheckAddress(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "ann", "ann@", "@example.com", "Ann <ann@example.com>", "a@b.c, d@e.f",
		"ann@localhost", "ann@example.com.", "a b@example.com", strings.Repeat("a", 250) + "@b.cd"} {
		if got, err := CheckAddress(in); err == nil {
			t.Errorf("CheckAddress(%q) = %q, want an error", in, got)
		}
	}
}

func sample() Invitation {
	return Invitation{To: "ann@example.com", InviterName: "Bob Builder", Project: "kino", Role: "write",
		URL: "https://run.example/invite/s3cr3t", ExpiresAt: time.Date(2026, 12, 9, 12, 36, 0, 0, time.UTC),
		Host: "run.example"}
}

func TestInvitationWords(t *testing.T) {
	i := sample()
	if got := i.subject(); got != "Bob Builder invited you to kino on FeRun" {
		t.Errorf("subject %q", got)
	}
	i.InviterName = ""
	if got := i.subject(); got != "You are invited to kino on FeRun" {
		t.Errorf("subject without inviter %q", got)
	}
	i.Environment = "prod"
	if got := i.what(); got != "the environment prod of the project kino" {
		t.Errorf("what %q", got)
	}
	p := Invitation{Account: "default", Role: "member", Platform: true, InviterName: "Op"}
	if p.subject() != "Op invited you to FeRun" || p.what() != "FeRun" || !strings.Contains(p.text(), "Op has invited you to FeRun. You make projects of your own") {
		t.Errorf("platform: %q %q\n%s", p.subject(), p.what(), p.text())
	}
	if m, err := p.Message(); err != nil || strings.Contains(m.HTML, "You join as") {
		t.Errorf("platform HTML names a role: %v", err)
	}
	i = Invitation{Account: "Platform", Role: "member"}
	if got := i.what(); got != "the account Platform" || i.name() != "Platform" {
		t.Errorf("account: %q %q", got, i.name())
	}
}

// TestComposeInvitation reads the composed mail back as a mail program
// would: headers, the related part with the alternative (text, HTML) and
// the mark, which the HTML names by its Content-ID.
func TestComposeInvitation(t *testing.T) {
	m, err := sample().Message()
	if err != nil {
		t.Fatal(err)
	}
	c := &SMTP{From: "noreply@run.example", FromName: "FeRun"}
	raw, err := c.Compose(m, time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got := msg.Header.Get("From"); got != `"FeRun" <noreply@run.example>` {
		t.Errorf("From %q", got)
	}
	if got := msg.Header.Get("To"); got != "<ann@example.com>" {
		t.Errorf("To %q", got)
	}
	dec := new(mime.WordDecoder)
	if subj, _ := dec.DecodeHeader(msg.Header.Get("Subject")); subj != "Bob Builder invited you to kino on FeRun" {
		t.Errorf("Subject %q", subj)
	}
	if !strings.HasSuffix(msg.Header.Get("Message-ID"), "@run.example>") {
		t.Errorf("Message-ID %q", msg.Header.Get("Message-ID"))
	}
	typ, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || typ != "multipart/related" {
		t.Fatalf("Content-Type %q: %v", typ, err)
	}
	rel := multipart.NewReader(msg.Body, params["boundary"])
	first, err := rel.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	atyp, aparams, _ := mime.ParseMediaType(first.Header.Get("Content-Type"))
	if atyp != "multipart/alternative" {
		t.Fatalf("first part %q", atyp)
	}
	alt := multipart.NewReader(first, aparams["boundary"])
	var text, html string
	for {
		p, err := alt.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(p) // NextPart undoes quoted-printable
		switch ct, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type")); ct {
		case "text/plain":
			text = string(b)
		case "text/html":
			html = string(b)
		}
	}
	for _, want := range []string{"Bob Builder has invited you to the project kino on FeRun, as write.",
		"https://run.example/invite/s3cr3t", "9 December 2026, 12:36 UTC", "ann@example.com"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	for _, want := range []string{`src="cid:ferun-mark@ferun"`, `href="https://run.example/invite/s3cr3t"`,
		"Bob Builder invited you to the project kino", ">write</strong>"} {
		if !strings.Contains(html, want) {
			t.Errorf("HTML lacks %q", want)
		}
	}
	if strings.Contains(html, "http://") || strings.Contains(html, "<link") || strings.Contains(html, "url(") {
		t.Error("the HTML loads something from outside")
	}
	img, err := rel.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	if got := img.Header.Get("Content-ID"); got != "<ferun-mark@ferun>" {
		t.Errorf("Content-ID %q", got)
	}
	if b, _ := io.ReadAll(img); len(b) == 0 {
		t.Error("the mark is empty")
	}
	if p := os.Getenv("FERUN_MAIL_PREVIEW"); p != "" {
		_ = os.WriteFile(p, []byte(strings.ReplaceAll(html, "cid:ferun-mark@ferun", "ferun-mark.png")), 0o644)
	}
}

// TestComposeEscapes: what a person typed (a name, a project) cannot
// become markup.
func TestComposeEscapes(t *testing.T) {
	i := sample()
	i.InviterName = `<script>x</script>`
	m, err := i.Message()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(m.HTML, "<script>") {
		t.Error("a name became markup")
	}
}
