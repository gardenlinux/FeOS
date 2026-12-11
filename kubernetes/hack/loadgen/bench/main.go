// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Command bench runs what the load test's bench needs besides the
// controller and the fake nodes, as processes on one machine: a real etcd
// and kube-apiserver (the binaries of controller-runtime's envtest, from
// -assets) and a registry in memory with one small image. It writes into
// its directory a kubeconfig of a cluster admin (a static token in the
// group system:masters), the image's reference and, once all of it
// answers, a file "ready"; it runs until SIGINT or SIGTERM and stops the
// two processes then. hack/loadgen/run.sh starts it; the CRDs and the
// objects of a run are its to apply.
//
//	bench -dir DIR -assets ASSETS [-apiserver-port 21443] [-etcd-port 21379] [-registry 127.0.0.1:21500]
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

type options struct {
	dir, assets       string
	apiPort, etcdPort int
	registry, image   string
}

func main() {
	var o options
	flag.StringVar(&o.dir, "dir", "", "the bench's directory: etcd's data, keys, logs, the kubeconfig (required)")
	flag.StringVar(&o.assets, "assets", os.Getenv("KUBEBUILDER_ASSETS"), "the directory of envtest's etcd and kube-apiserver")
	flag.IntVar(&o.apiPort, "apiserver-port", 21443, "the API server's port on 127.0.0.1")
	flag.IntVar(&o.etcdPort, "etcd-port", 21379, "etcd's client port on 127.0.0.1; the next one is its peer port")
	flag.StringVar(&o.registry, "registry", "127.0.0.1:21500", "the registry's address")
	flag.StringVar(&o.image, "image", "bench/tiny:1", "the image pushed to the registry, without the registry")
	flag.Parse()
	if o.dir == "" || o.assets == "" {
		fmt.Fprintln(os.Stderr, "usage: bench -dir DIR -assets ASSETS ...")
		os.Exit(2)
	}
	if err := run(o); err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

func run(o options) error {
	if err := os.MkdirAll(o.dir, 0o755); err != nil {
		return err
	}
	ready := filepath.Join(o.dir, "ready")
	_ = os.Remove(ready)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The registry first: the controller resolves every sandbox's image at
	// it, and nothing outside adds its own times or limits.
	ln, err := net.Listen("tcp", o.registry)
	if err != nil {
		return fmt.Errorf("registry: %w", err)
	}
	reg := &http.Server{Handler: registry.New(registry.Logger(log.New(io.Discard, "", 0))), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = reg.Serve(ln) }()
	defer reg.Close()
	ref, err := name.ParseReference(o.registry + "/" + o.image)
	if err != nil {
		return err
	}
	img, err := random.Image(1024, 1)
	if err != nil {
		return err
	}
	if err := remote.Write(ref, img); err != nil {
		return fmt.Errorf("push %s: %w", ref, err)
	}

	// The API server's credentials: a service account key, which it needs
	// to start, and a static token of a cluster admin, the controller's and
	// the load generator's.
	keyFile, pubFile := filepath.Join(o.dir, "sa.key"), filepath.Join(o.dir, "sa.pub")
	if err := writeKey(keyFile, pubFile); err != nil {
		return err
	}
	tok := make([]byte, 16)
	_, _ = rand.Read(tok)
	token := hex.EncodeToString(tok)
	tokens := filepath.Join(o.dir, "tokens.csv")
	if err := os.WriteFile(tokens, []byte(token+`,bench-admin,bench-admin,"system:masters"`+"\n"), 0o600); err != nil {
		return err
	}

	// etcd's data in the bench's directory (on tmpfs where the caller puts
	// it there): its fsyncs cost next to nothing, as they do not on a
	// cluster's disks.
	data := filepath.Join(o.dir, "etcd")
	_ = os.RemoveAll(data)
	etcdURL := fmt.Sprintf("http://127.0.0.1:%d", o.etcdPort)
	etcd, err := start(o.dir, "etcd", filepath.Join(o.assets, "etcd"),
		"--data-dir="+data, "--listen-client-urls="+etcdURL, "--advertise-client-urls="+etcdURL,
		fmt.Sprintf("--listen-peer-urls=http://127.0.0.1:%d", o.etcdPort+1), "--log-level=warn")
	if err != nil {
		return err
	}
	defer halt(etcd)
	server := fmt.Sprintf("https://127.0.0.1:%d", o.apiPort)
	api, err := start(o.dir, "apiserver", filepath.Join(o.assets, "kube-apiserver"),
		"--advertise-address=127.0.0.1", "--bind-address=127.0.0.1", fmt.Sprintf("--secure-port=%d", o.apiPort),
		"--etcd-servers="+etcdURL, "--cert-dir="+filepath.Join(o.dir, "apiserver-certs"),
		"--service-cluster-ip-range=10.0.0.0/24", "--allow-privileged=true",
		"--disable-admission-plugins=ServiceAccount", "--authorization-mode=RBAC",
		"--token-auth-file="+tokens, "--service-account-issuer="+server+"/",
		"--service-account-key-file="+pubFile, "--service-account-signing-key-file="+keyFile)
	if err != nil {
		return err
	}
	defer halt(api)
	if err := waitReady(ctx, server, token); err != nil {
		return err
	}
	kc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: bench
  cluster: {server: %q, insecure-skip-tls-verify: true}
users:
- name: bench-admin
  user: {token: %q}
contexts:
- name: bench
  context: {cluster: bench, user: bench-admin}
current-context: bench
`, server, token)
	if err := os.WriteFile(filepath.Join(o.dir, "kubeconfig"), []byte(kc), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(o.dir, "image"), []byte(ref.String()+"\n"), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(ready, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
		return err
	}
	fmt.Printf("bench: API server %s, etcd %s, registry %s, image %s\n", server, etcdURL, o.registry, ref)
	var died error
	select {
	case <-ctx.Done():
	case <-etcd.done:
		died = fmt.Errorf("etcd ended: %v", etcd.err)
	case <-api.done:
		died = fmt.Errorf("the API server ended: %v", api.err)
	}
	_ = os.Remove(ready)
	return died
}

func writeKey(keyFile, pubFile string) error {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		return err
	}
	pub, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		return err
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		return err
	}
	return os.WriteFile(pubFile, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub}), 0o644)
}

type proc struct {
	cmd  *exec.Cmd
	done chan struct{} // closed when it ended, with err
	err  error
}

// start runs a program with its output in <dir>/<name>.log; it dies with
// this process (Pdeathsig), so that a bench killed hard leaves nothing.
func start(dir, name, path string, args ...string) (*proc, error) {
	f, err := os.OpenFile(filepath.Join(dir, name+".log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(path, args...)
	cmd.Stdout, cmd.Stderr = f, f
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	p := &proc{cmd: cmd, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		f.Close()
		close(p.done)
	}()
	return p, nil
}

// halt stops a program: SIGTERM, then SIGKILL after 20 s.
func halt(p *proc) {
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(20 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// waitReady waits until the API server's /readyz answers 200.
func waitReady(ctx context.Context, server, token string) error {
	c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server+"/readyz", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if resp, err := c.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return errors.New("the API server did not become ready in 2 minutes")
}
