// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"strings"
	"testing"
)

// A call's event says what it was on, never what it carried.
func TestCallWhat(t *testing.T) {
	for _, c := range []struct {
		tool, args, want string
	}{
		{"bash", `{"command":"go test ./...\necho done","timeout":600}`, "go test ./... ⏎ echo done"},
		{"read", `{"path":"src/main.go","offset":10}`, "src/main.go"},
		{"write", `{"path":"a.txt","content":"SECRET=hunter2"}`, "a.txt (14 bytes)"},
		{"write", `{"path":"b.bin","bytes":4096}`, "b.bin (4096 bytes)"},
		{"edit", `{"path":"x.go","edits":[{"old":"password","new":"hunter2"}]}`, "x.go (1 edit)"},
		{"rg", `{"pattern":"TODO","path":"internal"}`, "TODO in internal"},
		{"fd", `{"pattern":"*.go"}`, "*.go"},
		{"process_start", `{"command":"npm run dev","name":"dev server","timeout":0}`, "dev server: npm run dev"},
		{"bash", `{"command":"claude -p hi","uid":1000}`, "claude -p hi (uid 1000)"},
		{"process_start", `{"command":"npm run dev","cwd":"/app","timeout":0,"uid":1000}`, "npm run dev in /app (uid 1000)"},
		{"process_logs", `{"id":"p3"}`, "p3"},
		{"process_list", `{}`, ""},
		{"webfetch", `{"url":"https://example.com/a/b?token=abc#x"}`, "https://example.com/a/b"},
		{"bash", `not json`, ""},
	} {
		if got := callWhat(c.tool, []byte(c.args)); got != c.want {
			t.Errorf("%s %s\n got %q\nwant %q", c.tool, c.args, got, c.want)
		}
	}
	long := callWhat("bash", []byte(`{"command":"`+strings.Repeat("ä", 300)+`"}`))
	if n := len([]rune(long)); n != whatMax+1 {
		t.Errorf("a long command: %d runes", n)
	}
	for _, leak := range []string{"hunter2", "SECRET", "password", "token=abc"} {
		for _, a := range []string{`{"path":"a.txt","content":"SECRET=hunter2"}`, `{"path":"x.go","edits":[{"old":"password","new":"hunter2"}]}`, `{"url":"https://e.com/?token=abc"}`} {
			for _, tool := range []string{"write", "edit", "webfetch"} {
				if strings.Contains(callWhat(tool, []byte(a)), leak) {
					t.Errorf("%s of %s leaks %q", tool, a, leak)
				}
			}
		}
	}
}
