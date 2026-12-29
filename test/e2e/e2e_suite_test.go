//go:build e2e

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

package e2e

import (
	"fmt"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/openshift/ocp-kea-dhcp/test/clusterguard"
)

// Run e2e tests using the Ginkgo runner. The suite installs and deletes
// bundles and namespaces, so it runs only with KEA_E2E=1 and against the
// kube context KEA_E2E_CONTEXT names, which must be the current one; every
// command it starts uses a kubeconfig of that context alone (see
// test/clusterguard).
func TestE2E(t *testing.T) {
	clusterguard.PinForTest(t)
	RegisterFailHandler(Fail)
	_, _ = fmt.Fprintf(GinkgoWriter, "Starting ocp-kea-dhcp suite\n")
	RunSpecs(t, "e2e suite")
}
