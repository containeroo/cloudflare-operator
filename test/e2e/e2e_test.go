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
	"fmt"
	"os"
	"os/exec"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/containeroo/cloudflare-operator/test/utils"
)

const namespace = "cloudflare-operator-system"

var _ = Describe("controller", Ordered, func() {
	AfterEach(func() {
		if !CurrentSpecReport().Failed() {
			return
		}
		By("collecting controller diagnostics before cleanup")
		for _, args := range [][]string{
			{
				"logs", "-n", namespace, "-l", "control-plane=controller-manager",
				"--all-containers=true", "--tail=200", "--prefix=true",
			},
			{"get", "ips,dnsrecords,zones", "--all-namespaces", "-o", "yaml"},
			{"get", "events", "-n", namespace, "--sort-by=.lastTimestamp"},
		} {
			output, err := utils.Run(exec.Command("kubectl", append([]string{"--request-timeout=15s"}, args...)...))
			_, _ = fmt.Fprintf(GinkgoWriter, "%s\nDiagnostic command error: %v\n", output, err)
		}
	})

	Context("Operator", func() {
		It("should run successfully", func() {
			var controllerPodName string
			var err error

			projectimage := os.Getenv("E2E_MANAGER_IMAGE")
			var cmd *exec.Cmd

			By("deploying the controller-manager")
			cmd = exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", projectimage))
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("installing Gateway API CRDs")
			cmd = exec.Command(
				"kubectl",
				"apply", "--server-side",
				"-f",
				os.Getenv("E2E_GATEWAY_CRDS"),
			)
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			cmd = exec.Command("kubectl", "-n", namespace, "set", "env", "deployment/cloudflare-operator-controller-manager",
				"CLOUDFLARE_BASE_URL=http://cloudflare-fixture:8080/")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("enabling gateway-api feature flag")
			cmd = exec.Command(
				"kubectl", "-n", namespace, "patch", "deployment", "cloudflare-operator-controller-manager",
				"--type=json",
				"-p",
				`[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--enable-gateway-api"}]`,
			)
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("waiting for controller-manager rollout")
			cmd = exec.Command(
				"kubectl",
				"-n",
				namespace,
				"rollout",
				"status",
				"deployment/cloudflare-operator-controller-manager",
				"--timeout",
				"2m",
			)
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("validating that the controller-manager pod is running as expected")
			verifyControllerUp := func() error {
				// Get pod name

				cmd = exec.Command("kubectl", "get",
					"pods", "-l", "control-plane=controller-manager",
					"-o", "go-template={{ range .items }}"+
						"{{ if not .metadata.deletionTimestamp }}"+
						"{{ .metadata.name }}"+
						"{{ \"\\n\" }}{{ end }}{{ end }}",
					"-n", namespace,
				)

				podOutput, err := utils.Run(cmd)
				ExpectWithOffset(2, err).NotTo(HaveOccurred())
				podNames := utils.GetNonEmptyLines(string(podOutput))
				if len(podNames) != 1 {
					return fmt.Errorf("expect 1 controller pods running, but got %d", len(podNames))
				}
				controllerPodName = podNames[0]
				ExpectWithOffset(2, controllerPodName).Should(ContainSubstring("controller-manager"))

				// Validate pod status
				cmd = exec.Command("kubectl", "get",
					"pods", controllerPodName, "-o", "jsonpath={.status.phase}",
					"-n", namespace,
				)
				status, err := utils.Run(cmd)
				ExpectWithOffset(2, err).NotTo(HaveOccurred())
				if string(status) != "Running" {
					return fmt.Errorf("controller pod in %s status", status)
				}
				return nil
			}
			EventuallyWithOffset(1, verifyControllerUp, time.Minute, time.Second).Should(Succeed())
		})
	})

	It("should reconcile account", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "config/samples/cloudflareoperatorio_v1_account.yaml")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyObjectReady, time.Minute, time.Second).
			WithArguments("account", "account-sample").Should(Succeed())
	})

	It("should reconcile zone", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "config/samples/cloudflareoperatorio_v1_zone.yaml")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyObjectReady, time.Minute, time.Second).WithArguments("zone", "zone-sample").Should(Succeed())
	})

	It("should reconcile ip", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "config/samples/cloudflareoperatorio_v1_ip.yaml")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyObjectReady, time.Minute, time.Second).
			WithArguments("ip", "ip-sample").Should(Succeed())
	})

	It("should reconcile dnsreocrd", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "config/samples/cloudflareoperatorio_v1_dnsrecord.yaml")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyObjectReady, time.Minute, time.Second).
			WithArguments("dnsrecord", "dnsrecord-sample").Should(Succeed())
	})

	It("should reconcile dnsrecord with ipRef", func() {
		Eventually(utils.VerifyDNSRecordContent, time.Minute, time.Second).
			WithArguments("dnsrecord-ip-ref-sample", "1.1.1.1").Should(Succeed())
	})

	It("should reconcile dnsrecord with ipRef when ip changes", func() {
		cmd := exec.Command("kubectl", "patch", "ip", "ip-sample", "--type=merge", "-p", `{"spec":{"address":"9.9.9.9"}}`)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyDNSRecordContent, time.Minute, time.Second).
			WithArguments("dnsrecord-ip-ref-sample", "9.9.9.9").Should(Succeed())
	})

	It("should create dnsrecord from an ingress", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "config/samples/networking_v1_ingress.yaml")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyObjectReady, time.Minute, time.Second).
			WithArguments("dnsrecord", "ingress-containeroo-test-org-3449ea82b5ef05d2").Should(Succeed())
	})

	It("should update dnsrecord when ingress annotations change", func() {
		cmd := exec.Command(
			"kubectl", "-n", namespace, "patch", "ingress", "ingress-sample",
			"--type=merge", "-p", `{"metadata":{"annotations":{"cloudflare-operator.io/content":"145.145.145.145"}}}`)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyDNSRecordContent, time.Minute, time.Second).
			WithArguments("ingress-containeroo-test-org-3449ea82b5ef05d2", "145.145.145.145").Should(Succeed())
	})

	It("should recreate dnsrecord when it gets deleted", func() {
		cmd := exec.Command("kubectl", "-n", namespace, "delete", "dnsrecord",
			"ingress-containeroo-test-org-3449ea82b5ef05d2")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyObjectReady, time.Minute, time.Second).
			WithArguments("dnsrecord", "ingress-containeroo-test-org-3449ea82b5ef05d2").Should(Succeed())
	})

	It("should delete dnsrecord when ingress annotations are absent", func() {
		cmd := exec.Command(
			"kubectl", "-n", namespace, "patch", "ingress", "ingress-sample",
			"--type=json", "-p", `[{"op": "remove", "path": "/metadata/annotations"}]`)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyDNSRecordAbsent, time.Minute, time.Second).
			WithArguments("ingress-containeroo-test-org-3449ea82b5ef05d2").Should(Succeed())
	})

	It("should create dnsrecord from an httproute", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "config/samples/gateway_v1_httproute.yaml")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyObjectReady, time.Minute, time.Second).
			WithArguments("dnsrecord", "sample-containeroo-test-org-318e73bfadc7384e").Should(Succeed())
	})

	It("should update dnsrecord when httproute annotations change", func() {
		cmd := exec.Command(
			"kubectl", "-n", namespace, "patch", "httproute", "sample-httproute",
			"--type=merge", "-p", `{"metadata":{"annotations":{"cloudflare-operator.io/content":"155.155.155.155"}}}`)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyDNSRecordContent, time.Minute, time.Second).
			WithArguments("sample-containeroo-test-org-318e73bfadc7384e", "155.155.155.155").Should(Succeed())
	})

	It("should delete dnsrecord when httproute annotations are absent", func() {
		cmd := exec.Command(
			"kubectl", "-n", namespace, "patch", "httproute", "sample-httproute",
			"--type=json", "-p", `[{"op": "remove", "path": "/metadata/annotations"}]`)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyDNSRecordAbsent, time.Minute, time.Second).
			WithArguments("sample-containeroo-test-org-318e73bfadc7384e").Should(Succeed())
	})

	It("should create dnsrecord from a tlsroute", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "config/samples/gateway_v1_tlsroute.yaml")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyObjectReady, time.Minute, time.Second).
			WithArguments("dnsrecord", "tls-containeroo-test-org-3f63503d27daba08").Should(Succeed())
	})

	It("should update dnsrecord when tlsroute annotations change", func() {
		cmd := exec.Command(
			"kubectl", "-n", namespace, "patch", "tlsroute", "sample-tlsroute",
			"--type=merge", "-p", `{"metadata":{"annotations":{"cloudflare-operator.io/content":"166.166.166.166"}}}`)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyDNSRecordContent, time.Minute, time.Second).
			WithArguments("tls-containeroo-test-org-3f63503d27daba08", "166.166.166.166").Should(Succeed())
	})

	It("should delete dnsrecord when tlsroute annotations are absent", func() {
		cmd := exec.Command(
			"kubectl", "-n", namespace, "patch", "tlsroute", "sample-tlsroute",
			"--type=json", "-p", `[{"op": "remove", "path": "/metadata/annotations"}]`)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyDNSRecordAbsent, time.Minute, time.Second).
			WithArguments("tls-containeroo-test-org-3f63503d27daba08").Should(Succeed())
	})

	It("should create dnsrecord from a grpcroute", func() {
		cmd := exec.Command("kubectl", "apply", "-f", "config/samples/gateway_v1_grpcroute.yaml")
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyObjectReady, time.Minute, time.Second).
			WithArguments("dnsrecord", "grpc-containeroo-test-org-8284ab5a8a398795").Should(Succeed())
	})

	It("should update dnsrecord when grpcroute annotations change", func() {
		cmd := exec.Command(
			"kubectl", "-n", namespace, "patch", "grpcroute", "sample-grpcroute",
			"--type=merge", "-p", `{"metadata":{"annotations":{"cloudflare-operator.io/content":"177.177.177.177"}}}`)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyDNSRecordContent, time.Minute, time.Second).
			WithArguments("grpc-containeroo-test-org-8284ab5a8a398795", "177.177.177.177").Should(Succeed())
	})

	It("should delete dnsrecord when grpcroute annotations are absent", func() {
		cmd := exec.Command(
			"kubectl", "-n", namespace, "patch", "grpcroute", "sample-grpcroute",
			"--type=json", "-p", `[{"op": "remove", "path": "/metadata/annotations"}]`)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred())

		Eventually(utils.VerifyDNSRecordAbsent, time.Minute, time.Second).
			WithArguments("grpc-containeroo-test-org-8284ab5a8a398795").Should(Succeed())
	})
	It("retains CRDs, records and account credentials when the operator is undeployed", func() {
		_, err := utils.Run(exec.Command("make", "undeploy"))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "-n", namespace, "get", "-o", "name",
			"crd/dnsrecords.cloudflare-operator.io", "dnsrecord/dnsrecord-sample", "secret/api-token-sample"))
		Expect(err).NotTo(HaveOccurred())
	})

})
