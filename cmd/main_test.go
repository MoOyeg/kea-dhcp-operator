package main

import (
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/cache"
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
