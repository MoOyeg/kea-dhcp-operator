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

// Package clusterguard keeps a test suite that changes a cluster from running
// against a cluster nobody chose for it.
//
// The e2e suite installs and deletes bundles and namespaces with kubectl and
// make. Run without a guard it uses whatever context the default kubeconfig
// happens to point at. Pin runs it only when asked to, only against the
// context named for it, and writes that context to a kubeconfig of its own,
// so a context switch elsewhere during the run cannot redirect it.
package clusterguard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const (
	// OptInEnv must be "1" for the suite to run at all.
	OptInEnv = "KEA_E2E"
	// ContextEnv names the kube context the suite may change. It is required
	// for every context, kind clusters included, and must be the current
	// context of the kubeconfig.
	ContextEnv = "KEA_E2E_CONTEXT"
)

// ErrNotOptedIn is returned by Pin when OptInEnv is not "1".
var ErrNotOptedIn = errors.New("set " + OptInEnv + "=1 to run a suite that changes a cluster")

// Pin checks the opt-in and the context, and writes the kubeconfig of that
// context alone to dir. It returns the path of the pinned kubeconfig and the
// context's name. The kubeconfig is read the way kubectl reads it: the files
// in KUBECONFIG, or ~/.kube/config without it.
//
// Nothing Pin returns or reports carries the credentials of the kubeconfig:
// errors name contexts, never clusters or users.
func Pin(dir string) (path, context string, err error) {
	if os.Getenv(OptInEnv) != "1" {
		return "", "", ErrNotOptedIn
	}
	want := os.Getenv(ContextEnv)
	if want == "" {
		return "", "", fmt.Errorf("refusing to run: %s does not name the kube context to change "+
			"(it is required for kind clusters too)", ContextEnv)
	}

	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := rules.Load()
	if err != nil {
		return "", "", fmt.Errorf("reading the kubeconfig: %w", err)
	}
	if _, ok := cfg.Contexts[want]; !ok {
		return "", "", fmt.Errorf("refusing to run: %s names kube context %q, which the kubeconfig does not have",
			ContextEnv, want)
	}
	if cfg.CurrentContext != want {
		return "", "", fmt.Errorf("refusing to run: %s names kube context %q but the current context is %q; "+
			"switch to it or name the current one", ContextEnv, want, cfg.CurrentContext)
	}

	// MinifyConfig keeps the current context with its cluster and user and
	// drops every other one; FlattenConfig copies the certificate and key
	// files it refers to into the kubeconfig.
	pinned := cfg.DeepCopy()
	if err := clientcmdapi.MinifyConfig(pinned); err != nil {
		return "", "", fmt.Errorf("refusing to run: kube context %q is incomplete: %w", want, err)
	}
	if err := clientcmdapi.FlattenConfig(pinned); err != nil {
		return "", "", fmt.Errorf("reading the files kube context %q refers to: %w", want, err)
	}
	path = filepath.Join(dir, "kubeconfig")
	if err := clientcmd.WriteToFile(*pinned, path); err != nil {
		return "", "", fmt.Errorf("writing the pinned kubeconfig: %w", err)
	}
	// WriteToFile creates the file 0600; make sure an existing one is too.
	if err := os.Chmod(path, 0o600); err != nil {
		return "", "", err
	}
	return path, want, nil
}

// PinForTest pins the cluster of a test: it skips t without the opt-in,
// fails it when the context is not the one named, and otherwise points
// KUBECONFIG at the pinned kubeconfig for the rest of t, for the test
// process and every command it starts.
func PinForTest(t testing.TB) {
	t.Helper()
	path, context, err := Pin(t.TempDir())
	if errors.Is(err, ErrNotOptedIn) {
		t.Skip(err.Error())
	}
	if err != nil {
		t.Fatal(err.Error())
	}
	t.Setenv("KUBECONFIG", path)
	t.Logf("pinned to kube context %q", context)
}
