package main

import (
	"context"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestScopeCache(t *testing.T) {
	var opts cache.Options
	for _, invalid := range []string{"", " ", "*", "a,b", "UPPER", "a.b", "-bad"} {
		if scopeCache(&opts, invalid) == nil || opts.DefaultNamespaces != nil {
			t.Fatalf("accepted invalid namespace %q", invalid)
		}
	}
	if err := scopeCache(&opts, "kea-system"); err != nil {
		t.Fatal(err)
	}
	if _, ok := opts.DefaultNamespaces["kea-system"]; !ok || len(opts.DefaultNamespaces) != 1 {
		t.Fatalf("unexpected namespace scope: %v", opts.DefaultNamespaces)
	}
}

func TestScopedSecretCache(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("envtest assets not configured")
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	direct, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"inside", "outside"} {
		if err := direct.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fixture"}}
		if err := direct.Create(ctx, secret); err != nil {
			t.Fatal(err)
		}
	}
	var opts cache.Options
	if err := scopeCache(&opts, "inside"); err != nil {
		t.Fatal(err)
	}
	c, err := cache.New(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetInformer(ctx, &corev1.Secret{}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	if !c.WaitForCacheSync(ctx) {
		t.Fatal("secret informer did not sync")
	}
	var secrets corev1.SecretList
	if err := c.List(ctx, &secrets); err != nil {
		t.Fatal(err)
	}
	if len(secrets.Items) != 1 || secrets.Items[0].Namespace != "inside" {
		t.Fatal("cache did not contain exactly the in-scope secret")
	}
}
