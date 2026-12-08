//go:build e2e

/*
Copyright 2025 containeroo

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
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containeroo/cloudflare-operator/test/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestE2E(t *testing.T) {
	dir := t.TempDir()
	cluster := "cfop-e2e-" + strings.ToLower(rand.Text()[:12])
	t.Setenv("KUBECONFIG", filepath.Join(dir, "kubeconfig"))
	kind := os.Getenv("KIND")
	if kind == "" {
		kind = "kind"
	}
	// Always create an isolated cluster, even when invoked directly with -tags=e2e.
	t.Cleanup(func() {
		if output, err := utils.Run(exec.Command(kind, "delete", "cluster", "--name", cluster)); err != nil {
			t.Errorf("deleting %s: %v: %s", cluster, err, output)
		}
	})
	run := func(cmd *exec.Cmd) string {
		t.Helper()
		out, err := utils.Run(cmd)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	run(exec.Command(kind, "create", "cluster", "--name", cluster,
		"--kubeconfig", os.Getenv("KUBECONFIG"), "--wait", "2m"))
	run(exec.Command("kubectl", "create", "namespace", namespace))

	removeImage := func(image string) {
		t.Cleanup(func() {
			if _, err := utils.Run(exec.Command("docker", "image", "rm", image)); err != nil {
				t.Errorf("removing test image %s: %v", image, err)
			}
		})
	}
	manager := os.Getenv("E2E_MANAGER_IMAGE")
	if manager == "" {
		manager = "cloudflare-operator:" + cluster
		run(exec.Command("make", "docker-build", "IMG="+manager))
		removeImage(manager)
	}
	t.Setenv("E2E_MANAGER_IMAGE", manager)
	fixture := "cloudflare-api:" + cluster
	// Docker receives only the compiled test provider, never the cluster kubeconfig.
	buildDir := t.TempDir()
	arch := run(exec.Command("kubectl", "get", "nodes", "-o", "jsonpath={.items[0].status.nodeInfo.architecture}"))
	build := exec.Command("go", "build", "-o", filepath.Join(buildDir, "provider"), "./test/e2e/provider")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	run(build)
	run(exec.Command("docker", "build", "--platform=linux/"+arch, "-t", fixture,
		"-f", "test/e2e/provider/Dockerfile", buildDir))
	removeImage(fixture)
	run(exec.Command(kind, "load", "docker-image", "--name", cluster, fixture, manager))
	run(exec.Command("kubectl", "-n", namespace, "run", "cloudflare-fixture", "--image="+fixture,
		"--labels=app=cloudflare-fixture", "--restart=Never", "--image-pull-policy=Never"))
	run(exec.Command("kubectl", "apply", "-f", "test/e2e/provider/service.yaml"))
	run(exec.Command("kubectl", "-n", namespace, "wait", "--for=condition=Ready",
		"pod/cloudflare-fixture", "--timeout=90s"))

	module := run(exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/gateway-api"))
	t.Setenv("E2E_GATEWAY_CRDS", filepath.Join(module, "config", "crd", "standard"))
	RegisterFailHandler(Fail)
	fmt.Fprintln(GinkgoWriter, "Starting cloudflare-operator suite") // nolint:errcheck
	RunSpecs(t, "e2e suite")
}
