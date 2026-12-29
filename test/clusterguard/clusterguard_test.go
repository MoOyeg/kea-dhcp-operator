/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package clusterguard

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// The tests run offline. The kubeconfig is a fixture with two contexts:
// kind-e2e, whose cluster is a TLS server in the test that answers /version
// only to the fixture's client certificate and token, and prod, whose
// cluster is an address reserved for documentation (192.0.2.1) that nothing
// connects to. Every test sets KUBECONFIG to the fixture before Pin reads it,
// so no test reads the kubeconfig of the user running it.

const (
	kindContext = "kind-e2e"
	prodContext = "prod"
	kindToken   = "kind-fixture-token-6f1c2a"
	prodToken   = "prod-fixture-token-93b7d4"

	serverCAFile   = "server-ca.crt"
	clientCertFile = "client.crt"
	clientKeyFile  = "client.key"
	pemCertificate = "CERTIFICATE"
)

// referencedFiles are the files the kind-e2e context refers to.
var referencedFiles = []string{serverCAFile, clientCertFile, clientKeyFile}

type fixture struct {
	kubeconfig string
	dir        string
	// secrets are strings that may be in a kubeconfig but never in what the
	// guard reports.
	secrets []string
	// requests counts the requests the API server answered.
	requests *atomic.Int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(OptInEnv, "")
	t.Setenv(ContextEnv, "")

	caKey, caCert, caPEM := newCA(t)
	clientCertPEM, clientKeyPEM := newClientCert(t, caKey, caCert)
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	requests := &atomic.Int64{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+kindToken || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"major":"1","minor":"34","gitVersion":"v1.34.0-fixture"}`)
	}))
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	serverCAPEM := pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: srv.Certificate().Raw})

	for name, data := range map[string][]byte{
		serverCAFile: serverCAPEM, clientCertFile: clientCertPEM, clientKeyFile: clientKeyPEM, "client-ca.crt": caPEM,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Relative file names: kubectl reads them next to the kubeconfig, and the
	// pinned kubeconfig in another directory must not depend on them.
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[kindContext] = &clientcmdapi.Cluster{Server: srv.URL, CertificateAuthority: serverCAFile}
	cfg.AuthInfos[kindContext] = &clientcmdapi.AuthInfo{Token: kindToken,
		ClientCertificate: clientCertFile, ClientKey: clientKeyFile}
	cfg.Contexts[kindContext] = &clientcmdapi.Context{Cluster: kindContext, AuthInfo: kindContext, Namespace: "default"}
	cfg.Clusters[prodContext] = &clientcmdapi.Cluster{Server: "https://192.0.2.1:6443", CertificateAuthorityData: caPEM}
	cfg.AuthInfos[prodContext] = &clientcmdapi.AuthInfo{Token: prodToken}
	cfg.Contexts[prodContext] = &clientcmdapi.Context{Cluster: prodContext, AuthInfo: prodContext}
	cfg.CurrentContext = kindContext
	kubeconfig := filepath.Join(dir, "config")
	if err := clientcmd.WriteToFile(*cfg, kubeconfig); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kubeconfig)

	return &fixture{kubeconfig: kubeconfig, dir: dir, requests: requests, secrets: []string{
		kindToken, prodToken,
		string(clientKeyPEM), base64.StdEncoding.EncodeToString(clientKeyPEM),
		pemBody(clientKeyPEM), pemBody(clientCertPEM),
	}}
}

// setCurrent changes the current context of the fixture's kubeconfig, as
// kubectl config use-context does.
func (f *fixture) setCurrent(t *testing.T, name string) {
	t.Helper()
	cfg, err := clientcmd.LoadFromFile(f.kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	cfg.CurrentContext = name
	if err := clientcmd.WriteToFile(*cfg, f.kubeconfig); err != nil {
		t.Fatal(err)
	}
}

// noSecrets fails t when text carries a credential of the fixture.
func (f *fixture) noSecrets(t *testing.T, what, text string) {
	t.Helper()
	for _, s := range f.secrets {
		if strings.Contains(text, s) {
			t.Errorf("%s carries a credential of the kubeconfig: %q", what, text)
		}
	}
}

// recorder is the testing.TB PinForTest gets: it records skips, failures,
// logs and environment changes instead of acting on the real test.
type recorder struct {
	testing.TB
	skipped, failed bool
	messages        []string
	env             map[string]string
}

func (r *recorder) Helper() {}
func (r *recorder) Logf(format string, args ...any) {
	r.messages = append(r.messages, fmt.Sprintf(format, args...))
}
func (r *recorder) Skip(args ...any) {
	r.skipped = true
	r.messages = append(r.messages, fmt.Sprint(args...))
	runtime.Goexit()
}
func (r *recorder) Fatal(args ...any) {
	r.failed = true
	r.messages = append(r.messages, fmt.Sprint(args...))
	runtime.Goexit()
}
func (r *recorder) Setenv(key, value string) { r.env[key] = value }

// pinForTest runs PinForTest on a recorder and returns it once PinForTest
// returned, skipped or failed.
func pinForTest(t *testing.T) *recorder {
	t.Helper()
	r := &recorder{TB: t, env: map[string]string{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		PinForTest(r)
	}()
	<-done
	return r
}

func TestPinSkipsWithoutTheOptIn(t *testing.T) {
	for _, value := range []string{"", "0", "true", "yes", " 1"} {
		t.Run(fmt.Sprintf("%s=%q", OptInEnv, value), func(t *testing.T) {
			f := newFixture(t)
			t.Setenv(OptInEnv, value)
			t.Setenv(ContextEnv, kindContext)
			dir := t.TempDir()
			if _, _, err := Pin(dir); !errors.Is(err, ErrNotOptedIn) {
				t.Fatalf("Pin returned %v, want ErrNotOptedIn", err)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("Pin wrote %d files without the opt-in", len(entries))
			}
			r := pinForTest(t)
			if !r.skipped || r.failed || len(r.env) != 0 {
				t.Errorf("PinForTest: skipped %t, failed %t, environment %v; want a skip and nothing else",
					r.skipped, r.failed, r.env)
			}
			if f.requests.Load() != 0 {
				t.Errorf("%d requests reached the API server", f.requests.Load())
			}
		})
	}
}

func TestPinRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		current, named string
		edit           func(cfg *clientcmdapi.Config)
		says           string
	}{
		"a kind context nobody named": {current: kindContext, named: "",
			says: "required for kind clusters too"},
		"another context than the current one": {current: kindContext, named: prodContext,
			says: `current context is "kind-e2e"`},
		"a kind context named while another is current": {current: prodContext, named: kindContext,
			says: `current context is "prod"`},
		"a context the kubeconfig does not have": {current: kindContext, named: "kind-other",
			says: "does not have"},
		"a context without its user": {current: kindContext, named: kindContext,
			edit: func(cfg *clientcmdapi.Config) { delete(cfg.AuthInfos, kindContext) },
			says: "incomplete"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.setCurrent(t, tc.current)
			if tc.edit != nil {
				cfg, err := clientcmd.LoadFromFile(f.kubeconfig)
				if err != nil {
					t.Fatal(err)
				}
				tc.edit(cfg)
				if err := clientcmd.WriteToFile(*cfg, f.kubeconfig); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(f.kubeconfig)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv(OptInEnv, "1")
			t.Setenv(ContextEnv, tc.named)

			dir := t.TempDir()
			path, _, err := Pin(dir)
			if err == nil || errors.Is(err, ErrNotOptedIn) {
				t.Fatalf("Pin returned %q, %v; want a refusal", path, err)
			}
			if !strings.Contains(err.Error(), tc.says) {
				t.Errorf("the refusal %q does not say %q", err, tc.says)
			}
			f.noSecrets(t, "the refusal", err.Error())
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("Pin wrote %d files although it refused", len(entries))
			}

			r := pinForTest(t)
			if !r.failed || r.skipped || len(r.env) != 0 {
				t.Errorf("PinForTest: failed %t, skipped %t, environment %v; want a failure and KUBECONFIG untouched",
					r.failed, r.skipped, r.env)
			}
			for _, m := range r.messages {
				f.noSecrets(t, "a test message", m)
			}
			if after, _ := os.ReadFile(f.kubeconfig); string(after) != string(before) {
				t.Error("the refusal changed the kubeconfig")
			}
			if f.requests.Load() != 0 {
				t.Errorf("%d requests reached the API server", f.requests.Load())
			}
		})
	}
}

func TestPinPinsTheNamedContext(t *testing.T) {
	f := newFixture(t)
	t.Setenv(OptInEnv, "1")
	t.Setenv(ContextEnv, kindContext)
	before, err := os.ReadFile(f.kubeconfig)
	if err != nil {
		t.Fatal(err)
	}

	r := pinForTest(t)
	if r.failed || r.skipped {
		t.Fatalf("PinForTest failed %t, skipped %t: %v", r.failed, r.skipped, r.messages)
	}
	pinned := r.env["KUBECONFIG"]
	if pinned == "" || pinned == f.kubeconfig {
		t.Fatalf("KUBECONFIG is %q, want a kubeconfig of its own", pinned)
	}
	for _, m := range r.messages {
		f.noSecrets(t, "a test message", m)
	}
	if want := fmt.Sprintf("pinned to kube context %q", kindContext); fmt.Sprint(r.messages) != "["+want+"]" {
		t.Errorf("PinForTest reported %q, want only %q", r.messages, want)
	}
	if after, _ := os.ReadFile(f.kubeconfig); string(after) != string(before) {
		t.Error("pinning changed the kubeconfig it read")
	}

	f.checkPinned(t, pinned)

	// It works: the API server answers it, which takes the server's CA, the
	// client certificate and the token.
	if v, err := serverVersion(pinned); err != nil || v != "v1.34.0-fixture" {
		t.Fatalf("the pinned kubeconfig does not reach its API server: %q, %v", v, err)
	}

	// It stays pinned: switching the context of the original kubeconfig and
	// removing the files it refers to changes nothing for the suite.
	f.setCurrent(t, prodContext)
	for _, file := range referencedFiles {
		if err := os.Remove(filepath.Join(f.dir, file)); err != nil {
			t.Fatal(err)
		}
	}
	if v, err := serverVersion(pinned); err != nil || v != "v1.34.0-fixture" {
		t.Fatalf("after a context switch elsewhere the pinned kubeconfig does not reach its API server: %q, %v", v, err)
	}
	if n := f.requests.Load(); n != 2 {
		t.Errorf("the API server answered %d requests, want 2", n)
	}
}

// checkPinned checks what the pinned kubeconfig holds: the kind-e2e
// context alone, with its files copied in, readable by its owner only.
func (f *fixture) checkPinned(t *testing.T, pinned string) {
	t.Helper()
	info, err := os.Stat(pinned)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("the pinned kubeconfig has mode %o, want 600", mode)
	}
	cfg, err := clientcmd.LoadFromFile(pinned)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CurrentContext != kindContext || len(cfg.Contexts) != 1 || len(cfg.Clusters) != 1 || len(cfg.AuthInfos) != 1 {
		t.Errorf("the pinned kubeconfig has current context %q and %d contexts, %d clusters, %d users; "+
			"want %q alone", cfg.CurrentContext, len(cfg.Contexts), len(cfg.Clusters), len(cfg.AuthInfos), kindContext)
	}
	if ctx := cfg.Contexts[kindContext]; ctx == nil || ctx.Namespace != "default" {
		t.Errorf("the pinned context is %+v, want the namespace kept", ctx)
	}
	data, err := os.ReadFile(pinned)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), prodToken) || strings.Contains(string(data), "192.0.2.1") {
		t.Error("the pinned kubeconfig carries the cluster or credentials of another context")
	}
	for _, file := range referencedFiles {
		if strings.Contains(string(data), file) {
			t.Errorf("the pinned kubeconfig still refers to %s instead of carrying it", file)
		}
	}
}

// serverVersion asks the API server of a kubeconfig for its version.
func serverVersion(kubeconfig string) (string, error) {
	rc, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return "", err
	}
	rc.Timeout = 10 * time.Second
	dc, err := discovery.NewDiscoveryClientForConfig(rc)
	if err != nil {
		return "", err
	}
	v, err := dc.ServerVersion()
	if err != nil {
		return "", err
	}
	return v.GitVersion, nil
}

func newCA(t *testing.T) (*ecdsa.PrivateKey, *x509.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "clusterguard-test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return key, cert, pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: der})
}

func newClientCert(t *testing.T, caKey *ecdsa.PrivateKey, ca *x509.Certificate) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "clusterguard-test-client"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// pemBody is the base64 of a PEM block without its header lines, the part a
// leak would show.
func pemBody(p []byte) string {
	b, _ := pem.Decode(p)
	return base64.StdEncoding.EncodeToString(b.Bytes)[:40]
}
