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

package utils

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:revive,staticcheck
)

// Run executes the provided command within this context
func Run(cmd *exec.Cmd) ([]byte, error) {
	dir, err := GetProjectDir()
	if err != nil {
		return nil, err
	}
	cmd.Dir = dir
	command := strings.Join(cmd.Args, " ")
	fmt.Fprintf(GinkgoWriter, "running: %s\n", command) // nolint:errcheck
	output, err := cmd.CombinedOutput()
	if err != nil {
		return output, fmt.Errorf("%s failed with error: (%v) %s", command, err, string(output))
	}

	return output, nil
}

// GetNonEmptyLines converts given command output string into individual objects
// according to line breakers, and ignores the empty elements in it.
func GetNonEmptyLines(output string) []string {
	var res []string
	for element := range strings.SplitSeq(output, "\n") {
		if element != "" {
			res = append(res, element)
		}
	}

	return res
}

// GetProjectDir will return the directory where the project is
func GetProjectDir() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return wd, err
	}
	for filepath.Dir(wd) != wd {
		if _, err := os.Stat(filepath.Join(wd, "go.mod")); err == nil {
			return wd, nil
		}
		wd = filepath.Dir(wd)
	}
	return "", fmt.Errorf("could not find go.mod from the working directory")
}

func VerifyObjectReady(objType, objName string) error {
	cmd := exec.Command(
		"kubectl",
		"get",
		objType,
		objName,
		"-n",
		"cloudflare-operator-system",
		"-o",
		"jsonpath={.status.conditions[?(@.type=='Ready')].status}",
	)
	status, err := Run(cmd)
	if err != nil {
		return err
	}
	if string(status) != "True" {
		return fmt.Errorf("%s %s is not ready", objType, objName)
	}
	return nil
}

func VerifyDNSRecordContent(objName, expectedContent string) error {
	cmd := exec.Command("kubectl", "-n", "cloudflare-operator-system", "get", "dnsrecord", objName,
		"-o", "jsonpath={.status.zoneID} {.status.recordID}")
	output, err := Run(cmd)
	if err != nil {
		return err
	}
	binding := strings.Fields(string(output))
	if len(binding) != 2 {
		return fmt.Errorf("dnsrecord %s has no complete Cloudflare binding yet", objName)
	}
	// Use the API server's service proxy to read the provider from outside Kind.
	resource := "/api/v1/namespaces/cloudflare-operator-system/services/http:cloudflare-fixture:http/proxy/zones/" +
		url.PathEscape(binding[0]) + "/dns_records/" + url.PathEscape(binding[1])
	output, err = Run(exec.Command("kubectl", "get", "--raw", resource))
	if err != nil {
		return err
	}
	var remote struct {
		Result struct {
			Content string `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(output, &remote); err != nil {
		return err
	}
	if remote.Result.Content != expectedContent {
		return fmt.Errorf("dnsrecord has unexpected content: %s", remote.Result.Content)
	}
	return nil
}

func VerifyDNSRecordAbsent(objName string) error {
	cmd := exec.Command(
		"kubectl",
		"get",
		"dnsrecord",
		objName,
		"-n",
		"cloudflare-operator-system",
	)
	status, err := Run(cmd)
	if err != nil {
		if strings.Contains(string(status), "NotFound") {
			return nil
		}
		return err
	}
	return fmt.Errorf("dnsrecord %s still exists", objName)
}
