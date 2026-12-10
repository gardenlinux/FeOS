// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/gardenlinux/feos/go/baseline"
)

// whatMax is the most runes of a command a call's event carries.
const whatMax = 200

// callWhat says what a call was on, for its ToolCall event: the command
// of bash and process_start, the path of a file, the pattern of a search,
// a URL without its query. Never a file's content, an edit's text, a
// process's environment or a request's body (ADR 0070): events are read
// by everyone who may get the namespace's events.
func callWhat(tool string, raw json.RawMessage) string {
	var a struct {
		Command string            `json:"command"`
		Path    string            `json:"path"`
		Pattern string            `json:"pattern"`
		Glob    json.RawMessage   `json:"glob"`
		ID      string            `json:"id"`
		URL     string            `json:"url"`
		Name    string            `json:"name"`
		Cwd     string            `json:"cwd"`
		Content *string           `json:"content"`
		Bytes   *int              `json:"bytes"`
		Edits   []json.RawMessage `json:"edits"`
		UID     int               `json:"uid"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &a) != nil {
		return ""
	}
	in := func(s, path string) string {
		if path != "" {
			return s + " in " + oneLine(path, whatMax)
		}
		return s
	}
	switch tool {
	case baseline.ToolBash:
		return as(oneLine(a.Command, whatMax), a.UID)
	case baseline.ToolProcessStart:
		s := oneLine(a.Command, whatMax)
		if a.Name != "" {
			s = oneLine(a.Name, 60) + ": " + s
		}
		return as(in(s, a.Cwd), a.UID)
	case baseline.ToolRead, baseline.ToolLs:
		return oneLine(a.Path, whatMax)
	case baseline.ToolWrite:
		switch {
		case a.Bytes != nil:
			return fmt.Sprintf("%s (%d bytes)", oneLine(a.Path, whatMax), *a.Bytes)
		case a.Content != nil:
			return fmt.Sprintf("%s (%d bytes)", oneLine(a.Path, whatMax), len(*a.Content))
		}
		return oneLine(a.Path, whatMax)
	case baseline.ToolEdit:
		n := len(a.Edits)
		noun := "edits"
		if n == 1 {
			noun = "edit"
		}
		return fmt.Sprintf("%s (%d %s)", oneLine(a.Path, whatMax), n, noun)
	case baseline.ToolRg, baseline.ToolFd:
		return in(oneLine(a.Pattern, 100), a.Path)
	case baseline.ToolProcessLogs, baseline.ToolProcessStop:
		return oneLine(a.ID, 60)
	case baseline.ToolWebfetch:
		u, err := url.Parse(a.URL)
		if err != nil || u.Host == "" {
			return ""
		}
		return oneLine(u.Scheme+"://"+u.Host+u.EscapedPath(), whatMax)
	}
	return ""
}

// as names the user a command runs as when it is not root.
func as(s string, uid int) string {
	if uid != 0 {
		return fmt.Sprintf("%s (uid %d)", s, uid)
	}
	return s
}

// oneLine puts s on one line and cuts it to n runes.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ⏎ ")), " ")
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
