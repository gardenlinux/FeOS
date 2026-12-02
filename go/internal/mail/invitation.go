// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package mail

import (
	"bytes"
	_ "embed"
	"html/template"
	"strings"
	"time"
)

// FeRun's mark, inline, in tones that read on white and, where a mail
// program darkens the mail, on black.
//
//go:embed ferun-mark.png
var markPNG []byte

const markCID = "ferun-mark@ferun"

// Invitation is what an invitation's mail says (ADR 0067).
type Invitation struct {
	To          string
	InviterName string // the person who invited, by name, else address; "" for a token
	Project     string // the project, "" for an account
	Environment string // the environment of an invitation to one, else ""
	Account     string // the account's title, "" for a project
	// Platform: an invitation to FeRun itself (the account default, made
	// by an operator): the person makes projects of their own.
	Platform  bool
	Role      string // read, write, admin; member, admin for an account
	URL       string // the invitation's page: <public URL>/invite/<token>
	ExpiresAt time.Time
	Host      string // the installation's host, e.g. run.fecore.dev
}

// what is the invitation's scope as words: "the project kino", "the
// environment prod of the project kino", "the account Platform".
func (i Invitation) what() string {
	switch {
	case i.Platform:
		return "FeRun"
	case i.Account != "":
		return "the account " + i.Account
	case i.Environment != "":
		return "the environment " + i.Environment + " of the project " + i.Project
	default:
		return "the project " + i.Project
	}
}

// name is the invitation's scope by name alone, for the subject.
func (i Invitation) name() string {
	if i.Platform {
		return "FeRun"
	}
	if i.Account != "" {
		return i.Account
	}
	return i.Project
}

// roleText says what the role lets the person do there.
func (i Invitation) roleText() string {
	if i.Platform {
		return "You make projects of your own and invite others to them."
	}
	if i.Account != "" {
		if i.Role == "admin" {
			return "You make projects on it and look after its people."
		}
		return "You make projects on it, and FeRun charges them to it."
	}
	switch i.Role {
	case "read":
		return "You see its services, deployments, logs and traces."
	case "write":
		return "You deploy, change its secrets, and run sandboxes and jobs."
	default:
		return "You deploy, run sandboxes, and look after its people and settings."
	}
}

func (i Invitation) subject() string {
	where := i.name() + " on FeRun"
	if i.Platform {
		where = "FeRun"
	}
	if i.InviterName != "" {
		return i.InviterName + " invited you to " + where
	}
	return "You are invited to " + where
}

func (i Invitation) expires() string { return i.ExpiresAt.UTC().Format("2 January 2006, 15:04 UTC") }

// Message is the invitation's mail.
func (i Invitation) Message() (Message, error) {
	var html bytes.Buffer
	if err := invitationHTML.Execute(&html, map[string]any{
		"Subject": i.subject(), "Inviter": i.InviterName, "What": i.what(), "Role": i.Role,
		"RoleText": i.roleText(), "Platform": i.Platform, "URL": i.URL, "Expires": i.expires(), "To": i.To, "Host": i.Host,
		"Mark": template.URL("cid:" + markCID),
	}); err != nil {
		return Message{}, err
	}
	return Message{
		To: i.To, Subject: i.subject(), Text: i.text(), HTML: html.String(),
		Inline: []Inline{{ContentID: markCID, ContentType: "image/png", Name: "ferun.png", Data: markPNG}},
	}, nil
}

func (i Invitation) text() string {
	var b strings.Builder
	who := "You are"
	if i.InviterName != "" {
		who = i.InviterName + " has"
	}
	if i.Platform {
		b.WriteString(who + " invited you to FeRun. " + i.roleText() + "\n\n")
	} else {
		b.WriteString(who + " invited you to " + i.what() + " on FeRun, as " + i.Role + ". " + i.roleText() + "\n\n")
	}
	b.WriteString("Accept the invitation:\n" + i.URL + "\n\n")
	b.WriteString("You sign in as " + i.To + ": with your company's account where your company has one, " +
		"else with a password you choose on the way.\n\n")
	b.WriteString("The link works once, until " + i.expires() + ".\n\n")
	b.WriteString("-- \nFeRun, containers and agent sandboxes on microVMs. " + i.Host + "\n" +
		"You get this mail because someone invited " + i.To + ". If you did not expect it, ignore it: " +
		"nothing happens until you open the link.\n")
	return b.String()
}

// invitationHTML is the mail's HTML: tables and inline styles, as mail
// programs need them, in the console's light colours on white, nothing
// from outside, the mark inline. It claims no dark mode: a mail program
// in dark mode darkens it on its own, white to black (Outlook on a phone
// paints every background grey once a mail says it brings dark colours),
// and only white backgrounds turn black cleanly, so the page and the card
// are white and nothing else is tinted.
var invitationHTML = template.Must(template.New("invitation").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light">
<meta name="supported-color-schemes" content="light">
<title>{{.Subject}}</title>
</head>
<body style="margin:0;padding:0;background:#ffffff;-webkit-text-size-adjust:100%">
<div style="display:none;max-height:0;overflow:hidden;opacity:0">{{.RoleText}} The link works once, until {{.Expires}}.</div>
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="background:#ffffff">
<tr><td align="center" style="padding:40px 16px">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="max-width:520px">

<tr><td style="padding:0 4px 22px">
<table role="presentation" cellpadding="0" cellspacing="0" border="0"><tr>
<td style="vertical-align:middle;padding-right:12px">
<img src="{{.Mark}}" width="36" height="36" alt="" style="display:block;border:0">
</td>
<td style="vertical-align:middle;font-family:'Share Tech Mono','JetBrains Mono',ui-monospace,Menlo,Consolas,monospace;font-size:24px;letter-spacing:2px;color:#1d2430">Fe<span style="color:#3445b4">Run</span></td>
</tr></table>
</td></tr>

<tr><td style="background:#ffffff;border:1px solid #d5dce6;border-radius:12px;padding:0">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0">
<tr><td style="height:4px;line-height:4px;font-size:0;border-radius:12px 12px 0 0;background:#3445b4">&nbsp;</td></tr>
<tr><td style="padding:34px 36px 8px;font-family:'IBM Plex Sans',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif">
<p style="margin:0 0 10px;font-size:12px;font-weight:600;letter-spacing:1.2px;text-transform:uppercase;color:#c97a00">Invitation</p>
<h1 style="margin:0 0 18px;font-size:23px;line-height:1.3;font-weight:600;color:#1d2430">{{if .Inviter}}{{.Inviter}} invited you to {{.What}}{{else}}You are invited to {{.What}}{{end}}</h1>
{{if not .Platform}}<p style="margin:0 0 8px;font-size:15px;line-height:1.6;color:#4f5a70">You join as <strong style="color:#3445b4;font-weight:700">{{.Role}}</strong>.</p>{{end}}
<p style="margin:0 0 26px;font-size:15px;line-height:1.6;color:#4f5a70">{{.RoleText}}</p>
<table role="presentation" cellpadding="0" cellspacing="0" border="0"><tr>
<td style="border-radius:8px;background:#3445b4"><a href="{{.URL}}" style="display:inline-block;padding:13px 26px;font-family:'IBM Plex Sans',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;font-size:15px;font-weight:600;color:#ffffff;text-decoration:none;border-radius:8px">Accept invitation</a></td>
</tr></table>
</td></tr>
<tr><td style="padding:22px 36px 30px;font-family:'IBM Plex Sans',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0">
<tr><td style="padding:2px 0 2px 14px;border-left:3px solid #c97a00;font-size:13px;line-height:1.55;color:#4f5a70">
<strong style="color:#1d2430">How you sign in.</strong> As <span style="color:#1d2430">{{.To}}</span>: with your company's account where your company has one, else with a password you choose on the way.
</td></tr></table>
<p style="margin:18px 0 0;font-size:12px;line-height:1.55;color:#66718a">The link works once, until {{.Expires}}. If the button does not open, copy this address into your browser:<br>
<a href="{{.URL}}" style="color:#3445b4;word-break:break-all">{{.URL}}</a></p>
</td></tr>
</table>
</td></tr>

<tr><td style="padding:22px 8px 0;font-family:'IBM Plex Sans',-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;font-size:12px;line-height:1.6;color:#66718a;text-align:center">
FeRun: containers and agent sandboxes on microVMs{{if .Host}} &middot; {{.Host}}{{end}}<br>
You get this mail because someone invited {{.To}}. If you did not expect it, ignore it: nothing happens until you open the link.
</td></tr>

</table>
</td></tr>
</table>
</body>
</html>
`))
