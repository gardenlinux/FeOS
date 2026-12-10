// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Command kubectl-sandbox calls sandboxes at the sandbox API from a person's
// machine, as a kubectl plugin (BACKLOG: a command line):
//
//	kubectl sandbox exec <sandbox> [-n ns] [--as-sa agent] -- <command>
//	kubectl sandbox mcp  <sandbox> [-n ns] [--as-sa agent]
//	kubectl sandbox port-forward <sandbox> <local>:<port> [-n ns] [--as-sa agent]
//
// It forwards a local port to the sandbox API's Service, requests a token
// of the service account for the sandbox API's audience, and calls. "mcp"
// serves the sandbox as an MCP server on standard input and output, for
// MCP clients that start a command rather than dial an address (ADR 0070).
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	apiNamespace = "feos-system"
	apiHost      = "feos-sandbox-api.feos-system.svc"
	audience     = "sandbox.feos.neonephos.org"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: kubectl sandbox exec|mcp <sandbox> [-n namespace] [--as-sa service-account] [--uid uid] [-- command]")
		os.Exit(2)
	}
	verb, name := os.Args[1], os.Args[2]
	fs := flag.NewFlagSet("sandbox", flag.ExitOnError)
	ns := fs.String("n", "", "the sandbox's namespace (default: the context's)")
	sa := fs.String("as-sa", "agent", "the service account of the namespace to call as")
	uid := fs.Int("uid", 0, "the user exec runs the command as (0: root)")
	args := os.Args[3:]
	var ports string
	if verb == "port-forward" && len(args) > 0 {
		ports, args = args[0], args[1:]
	}
	var cmd []string
	for i, a := range args {
		if a == "--" {
			cmd, args = args[i+1:], args[:i]
			break
		}
	}
	_ = fs.Parse(args)
	c, err := connect(*ns, *sa)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kubectl-sandbox:", err)
		os.Exit(1)
	}
	defer c.close()
	base := "https://" + apiHost + ":" + strconv.Itoa(c.port) + "/v1/namespaces/" + c.ns + "/sandboxes/" + name
	switch verb {
	case "exec":
		os.Exit(c.exec(base, strings.Join(cmd, " "), *uid))
	case "mcp":
		if err := c.mcp(base + "/mcp"); err != nil {
			fmt.Fprintln(os.Stderr, "kubectl-sandbox:", err)
			os.Exit(1)
		}
	case "port-forward":
		if err := c.portForward(base, ports); err != nil {
			fmt.Fprintln(os.Stderr, "kubectl-sandbox:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "kubectl-sandbox: exec or mcp")
		os.Exit(2)
	}
}

type conn struct {
	ns    string
	port  int
	token string
	http  *http.Client
	pf    *exec.Cmd
	tls   *tls.Config
}

func connect(ns, sa string) (*conn, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{})
	if ns == "" {
		n, _, err := cc.Namespace()
		if err != nil {
			return nil, err
		}
		ns = n
	}
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	exp := int64(3600)
	tr, err := kube.CoreV1().ServiceAccounts(ns).CreateToken(ctx, sa, &authnv1.TokenRequest{
		Spec: authnv1.TokenRequestSpec{Audiences: []string{audience}, ExpirationSeconds: &exp},
	}, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("a token of %s/%s: %w", ns, sa, err)
	}
	cm, err := kube.CoreV1().ConfigMaps(apiNamespace).Get(ctx, "feos-sandboxes-ca", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("the sandbox API's CA: %w", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(cm.Data["ca.crt"]))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	pf := exec.Command("kubectl", "-n", apiNamespace, "port-forward", "svc/feos-sandbox-api", fmt.Sprintf("%d:443", port))
	// The port-forward ends with the plugin, however the plugin ends
	// (on Linux; elsewhere when the plugin closes it).
	endWithParent(pf)
	if err := pf.Start(); err != nil {
		return nil, err
	}
	for i := 0; i < 100; i++ {
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond); err == nil {
			c.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", port))
	}
	return &conn{ns: ns, port: port, token: tr.Status.Token, pf: pf,
		tls: &tls.Config{RootCAs: pool, ServerName: apiHost, NextProtos: []string{"http/1.1"}},
		http: &http.Client{Transport: &http.Transport{
			DialContext: dial, TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: apiHost},
		}}}, nil
}

func (c *conn) close() {
	if c.pf != nil && c.pf.Process != nil {
		_ = c.pf.Process.Kill()
	}
}

func (c *conn) exec(base, command string, uid int) int {
	args := map[string]any{"command": command}
	if uid != 0 {
		args["uid"] = uid
	}
	body, _ := json.Marshal(args)
	req, _ := http.NewRequest(http.MethodPost, base+"/exec", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kubectl-sandbox:", err)
		return 1
	}
	defer resp.Body.Close()
	var out struct {
		ExitCode int    `json:"exitCode"`
		Output   string `json:"output"`
		Error    string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "kubectl-sandbox: %s: %s\n", resp.Status, out.Error)
		return 1
	}
	fmt.Print(out.Output)
	return out.ExitCode
}

// mcp relays newline-delimited JSON-RPC from standard input to the sandbox
// API's MCP endpoint and its answers, JSON or server-sent events, back.
func (c *conn) mcp(url string) error {
	var mu sync.Mutex
	write := func(b []byte) {
		mu.Lock()
		defer mu.Unlock()
		os.Stdout.Write(append(bytes.TrimSpace(b), '\n'))
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 64<<20)
	var wg sync.WaitGroup
	for in.Scan() {
		msg := append([]byte(nil), in.Bytes()...)
		if len(bytes.TrimSpace(msg)) == 0 {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.post(url, msg, write); err != nil {
				var m struct {
					ID json.RawMessage `json:"id"`
				}
				if json.Unmarshal(msg, &m) == nil && len(m.ID) > 0 {
					e, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID,
						"error": map[string]any{"code": -32603, "message": err.Error()}})
					write(e)
				}
			}
		}()
	}
	wg.Wait()
	return in.Err()
}

func (c *conn) post(url string, msg []byte, write func([]byte)) error {
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(msg))
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusAccepted {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(b))
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(b)) > 0 {
			write(b)
		}
		return nil
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	var data []byte
	for sc.Scan() {
		line := sc.Bytes()
		switch {
		case bytes.HasPrefix(line, []byte("data:")):
			data = append(data, bytes.TrimSpace(line[5:])...)
		case len(line) == 0 && len(data) > 0:
			write(data)
			data = nil
		}
	}
	if len(data) > 0 {
		write(data)
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// portForward listens on a local port and carries each connection to the
// port in the sandbox, over an HTTP/1.1 Upgrade at the sandbox API.
func (c *conn) portForward(base, ports string) error {
	local, remote, ok := strings.Cut(ports, ":")
	if !ok {
		local, remote = ports, ports
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+local)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Forwarding from %s to port %s of the sandbox\n", l.Addr(), remote)
	path := strings.TrimPrefix(base, "https://"+apiHost+":"+strconv.Itoa(c.port)) + "/ports/" + remote
	for {
		lc, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer lc.Close()
			if err := c.forward(lc, path); err != nil {
				fmt.Fprintln(os.Stderr, "kubectl-sandbox:", err)
			}
		}()
	}
}

func (c *conn) forward(lc net.Conn, path string) error {
	raw, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", c.port))
	if err != nil {
		return err
	}
	tc := tls.Client(raw, c.tls)
	defer tc.Close()
	fmt.Fprintf(tc, "GET %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nConnection: Upgrade\r\nUpgrade: feos-portforward\r\n\r\n",
		path, apiHost, c.token)
	br := bufio.NewReader(tc)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(b))
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(tc, lc); done <- struct{}{} }()
	go func() { _, _ = io.Copy(lc, br); done <- struct{}{} }()
	<-done
	return nil
}
