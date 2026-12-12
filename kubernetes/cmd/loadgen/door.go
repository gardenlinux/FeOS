// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// probeCommand takes the guest's clock first, as startupbench's probe.
const probeCommand = `echo $EPOCHREALTIME`

// door calls the sandbox API's exec.
type door struct {
	url, token string
	http       *http.Client
}

func newDoor(url, tokenFile, caFile string) (*door, error) {
	tok, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("the door's token: %w", err)
	}
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("the door's CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("the door's CA: no certificate")
	}
	return &door{url: strings.TrimRight(url, "/"), token: strings.TrimSpace(string(tok)), http: &http.Client{
		Timeout: 5 * time.Minute,
		Transport: &http.Transport{
			TLSClientConfig:     &tls.Config{RootCAs: pool},
			MaxIdleConnsPerHost: 512, IdleConnTimeout: 5 * time.Minute,
		},
	}}, nil
}

type execResult struct {
	sent, guest, done int64
	err               string
}

// exec runs the probe in the sandbox: sent, the guest's clock when it ran,
// the answer read (unix ns).
func (d *door) exec(ns, name string) (e execResult) {
	body, _ := json.Marshal(map[string]string{"command": probeCommand})
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/v1/namespaces/%s/sandboxes/%s/exec", d.url, ns, name), bytes.NewReader(body))
	if err != nil {
		e.err = err.Error()
		return e
	}
	req.Header.Set("Authorization", "Bearer "+d.token)
	req.Header.Set("Content-Type", "application/json")
	e.sent = now()
	resp, err := d.http.Do(req)
	if err != nil {
		e.done, e.err = now(), err.Error()
		return e
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	e.done = now()
	var a struct {
		ExitCode int    `json:"exitCode"`
		Output   string `json:"output"`
		Error    string `json:"error"`
	}
	_ = json.Unmarshal(data, &a)
	switch {
	case resp.StatusCode != http.StatusOK:
		e.err = fmt.Sprintf("%s: %s", resp.Status, strings.TrimSpace(string(data)))
	case a.Error != "":
		e.err = a.Error
	case a.ExitCode != 0:
		e.err = fmt.Sprintf("exit code %d", a.ExitCode)
	}
	if sec, frac, ok := strings.Cut(strings.TrimSpace(a.Output), "."); ok {
		s, _ := strconv.ParseInt(sec, 10, 64)
		us, _ := strconv.ParseInt((frac + "000000")[:6], 10, 64)
		e.guest = s*1e9 + us*1e3
	}
	return e
}
