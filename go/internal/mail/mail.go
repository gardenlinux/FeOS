// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package mail is ferund's mail (ADR 0067): the invitations it sends to an
// address, over SMTP with the standard library. A mail is plain text with
// an HTML part beside it that loads nothing from outside: its images go
// inline (multipart/related, cid:).
package mail

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

// Security is how an SMTP connection is protected.
const (
	SecurityStartTLS = "starttls" // plain first, then STARTTLS (port 587)
	SecurityTLS      = "tls"      // TLS from the first byte (port 465)
	SecurityNone     = "none"     // no TLS: a relay on the same host only
)

// SMTP is a server and the account ferund sends with.
type SMTP struct {
	Host     string
	Port     int
	Security string // SecurityStartTLS (""), SecurityTLS, SecurityNone
	Username string // "": no authentication
	Password string
	From     string // the sender's address, e.g. noreply@fecore.dev
	FromName string // the sender's name, e.g. FeRun
}

// Message is one mail to one address.
type Message struct {
	To      string
	Subject string
	Text    string
	HTML    string
	Inline  []Inline
}

// Inline is an image the HTML part names as cid:<ContentID>.
type Inline struct {
	ContentID   string
	ContentType string
	Name        string
	Data        []byte
}

// CheckAddress reports whether v is one plain address (no name, no
// list), as an invitation is sent to: the address, or an error that says
// why not.
func CheckAddress(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 254 {
		return "", errors.New("an e-mail address of at most 254 characters")
	}
	a, err := mail.ParseAddress(v)
	if err != nil || a.Name != "" || a.Address != v || strings.ContainsAny(v, " \t\r\n<>,;") {
		return "", fmt.Errorf("%q is not an e-mail address", v)
	}
	local, domain, _ := strings.Cut(v, "@")
	if local == "" || !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return "", fmt.Errorf("%q is not an e-mail address", v)
	}
	return local + "@" + strings.ToLower(domain), nil
}

// Send sends m.
func (c *SMTP) Send(ctx context.Context, m Message) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	to, err := CheckAddress(m.To)
	if err != nil {
		return fmt.Errorf("recipient: %w", err)
	}
	m.To = to
	msg, err := c.Compose(m, time.Now())
	if err != nil {
		return err
	}
	addr := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	tlsConfig := &tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12}
	var conn net.Conn
	if c.Security == SecurityTLS {
		conn, err = (&tls.Dialer{Config: tlsConfig}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("connect to %s: %w", addr, err)
	}
	defer conn.Close()
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	}
	client, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		return fmt.Errorf("greeting from %s: %w", addr, err)
	}
	defer client.Close()
	if c.Security == "" || c.Security == SecurityStartTLS {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return errors.New("the server offers no STARTTLS")
		}
		if err := client.StartTLS(tlsConfig); err != nil {
			return fmt.Errorf("STARTTLS: %w", err)
		}
	}
	if c.Username != "" {
		if err := client.Auth(smtp.PlainAuth("", c.Username, c.Password, c.Host)); err != nil {
			return fmt.Errorf("login: %w", err)
		}
	}
	if err := client.Mail(c.From); err != nil {
		return fmt.Errorf("sender %s: %w", c.From, err)
	}
	if err := client.Rcpt(m.To); err != nil {
		return fmt.Errorf("recipient %s: %w", m.To, err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("data: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("data: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("data: %w", err)
	}
	return client.Quit()
}

// Compose builds the message: headers, then multipart/related holding
// multipart/alternative (text, HTML; quoted-printable) and the inline
// images (base64). Without images it is multipart/alternative alone.
func (c *SMTP) Compose(m Message, now time.Time) ([]byte, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	domain := "localhost"
	if _, d, ok := strings.Cut(c.From, "@"); ok && d != "" {
		domain = d
	}
	var b bytes.Buffer
	header := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	header("From", (&mail.Address{Name: c.FromName, Address: c.From}).String())
	header("To", (&mail.Address{Address: m.To}).String())
	header("Subject", mime.QEncoding.Encode("utf-8", m.Subject))
	header("Date", now.UTC().Format(time.RFC1123Z))
	header("Message-ID", "<"+hex.EncodeToString(id)+"@"+domain+">")
	header("Auto-Submitted", "auto-generated")
	header("MIME-Version", "1.0")

	alt := func(w io.Writer) (*multipart.Writer, error) {
		mw := multipart.NewWriter(w)
		for _, part := range []struct{ typ, body string }{{"text/plain", m.Text}, {"text/html", m.HTML}} {
			p, err := mw.CreatePart(textproto.MIMEHeader{
				"Content-Type":              {part.typ + `; charset="utf-8"`},
				"Content-Transfer-Encoding": {"quoted-printable"},
			})
			if err != nil {
				return nil, err
			}
			if err := writeQP(p, part.body); err != nil {
				return nil, err
			}
		}
		return mw, mw.Close()
	}
	if len(m.Inline) == 0 {
		var body bytes.Buffer
		mw, err := alt(&body)
		if err != nil {
			return nil, err
		}
		header("Content-Type", `multipart/alternative; boundary="`+mw.Boundary()+`"`)
		b.WriteString("\r\n")
		b.Write(body.Bytes())
		return b.Bytes(), nil
	}
	var body bytes.Buffer
	rel := multipart.NewWriter(&body)
	var inner bytes.Buffer
	mw, err := alt(&inner)
	if err != nil {
		return nil, err
	}
	p, err := rel.CreatePart(textproto.MIMEHeader{"Content-Type": {`multipart/alternative; boundary="` + mw.Boundary() + `"`}})
	if err != nil {
		return nil, err
	}
	if _, err := p.Write(inner.Bytes()); err != nil {
		return nil, err
	}
	for _, img := range m.Inline {
		p, err := rel.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {img.ContentType + `; name="` + img.Name + `"`},
			"Content-Transfer-Encoding": {"base64"},
			"Content-ID":                {"<" + img.ContentID + ">"},
			"Content-Disposition":       {`inline; filename="` + img.Name + `"`},
		})
		if err != nil {
			return nil, err
		}
		if err := writeBase64(p, img.Data); err != nil {
			return nil, err
		}
	}
	if err := rel.Close(); err != nil {
		return nil, err
	}
	header("Content-Type", `multipart/related; type="multipart/alternative"; boundary="`+rel.Boundary()+`"`)
	b.WriteString("\r\n")
	b.Write(body.Bytes())
	return b.Bytes(), nil
}

func writeQP(w io.Writer, text string) error {
	qp := quotedprintable.NewWriter(w)
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
	if _, err := qp.Write([]byte(text)); err != nil {
		return err
	}
	return qp.Close()
}

// writeBase64 writes data in lines of 76 characters (RFC 2045).
func writeBase64(w io.Writer, data []byte) error {
	enc := base64.StdEncoding.EncodeToString(data)
	for len(enc) > 76 {
		if _, err := io.WriteString(w, enc[:76]+"\r\n"); err != nil {
			return err
		}
		enc = enc[76:]
	}
	_, err := io.WriteString(w, enc+"\r\n")
	return err
}
