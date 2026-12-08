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

package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	cloudflareoperatoriov1 "github.com/containeroo/cloudflare-operator/api/v1"
	intconditions "github.com/containeroo/cloudflare-operator/internal/conditions"
	"github.com/containeroo/cloudflare-operator/internal/metrics"
	intpredicates "github.com/containeroo/cloudflare-operator/internal/predicates"
	"github.com/itchyny/gojq"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// IPReconciler reconciles a IP object
type IPReconciler struct {
	client.Client
	secretReader client.Reader

	HTTPClientTimeout        time.Duration
	DefaultReconcileInterval time.Duration

	RetryInterval time.Duration
	transport     http.RoundTripper
}

// SetupWithManager sets up the controller with the Manager.
func (r *IPReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.secretReader = mgr.GetAPIReader()
	return ctrl.NewControllerManagedBy(mgr).
		For(&cloudflareoperatoriov1.IP{}, builder.WithPredicates(intpredicates.ResourceChanged{})).
		Complete(r)
}

// +kubebuilder:rbac:groups=cloudflare-operator.io,resources=ips,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=cloudflare-operator.io,resources=ips/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cloudflare-operator.io,resources=ips/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *IPReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	ip := &cloudflareoperatoriov1.IP{}
	if err := r.Get(ctx, req.NamespacedName, ip); err != nil {
		if apierrors.IsNotFound(err) {
			metrics.IpFailureCounter.Forget(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Older releases added a finalizer for in-process metrics.
	if changed, err := setFinalizer(ctx, r.Client, ip, false); changed || err != nil {
		return ctrl.Result{RequeueAfter: time.Second}, err
	}
	if !ip.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	defer persistStatus(ctx, r.Client, ip.DeepCopy(), ip, &retErr)

	return r.reconcileIP(ctx, ip), nil
}

// reconcileIP reconciles the ip
func (r *IPReconciler) reconcileIP(ctx context.Context, ip *cloudflareoperatoriov1.IP) ctrl.Result {
	var (
		resolvedAddress string
		requeueAfter    time.Duration
	)

	switch ip.Spec.Type {
	case "static":
		var err error
		resolvedAddress, err = r.handleStatic(ip)
		if err != nil {
			intconditions.MarkFalse(ip, err)
			return ctrl.Result{}
		}
	case "dynamic":
		var err error
		resolvedAddress, requeueAfter, err = r.handleDynamic(ctx, ip)
		if err != nil {
			intconditions.MarkFalse(ip, err)
			return ctrl.Result{RequeueAfter: r.RetryInterval}
		}
	default:
		intconditions.MarkFalse(ip, errors.New("IP type must be static or dynamic"))
		return ctrl.Result{}
	}

	ip.Status.Address = resolvedAddress
	intconditions.MarkTrue(ip, "IP is ready")

	if requeueAfter > 0 {
		return ctrl.Result{RequeueAfter: requeueAfter}
	}

	return ctrl.Result{}
}

// handleStatic handles the static ip
func (r *IPReconciler) handleStatic(ip *cloudflareoperatoriov1.IP) (string, error) {
	if ip.Spec.Address == "" {
		return "", errors.New("address is required for static IPs")
	}
	if net.ParseIP(ip.Spec.Address) == nil {
		return "", fmt.Errorf("IP address %q is not valid", ip.Spec.Address)
	}
	return ip.Spec.Address, nil
}

// handleDynamic handles the dynamic ip
func (r *IPReconciler) handleDynamic(ctx context.Context, ip *cloudflareoperatoriov1.IP) (string, time.Duration, error) {
	reconcileInterval := positiveInterval(r.DefaultReconcileInterval)
	if ip.Spec.Interval != nil {
		reconcileInterval = ip.Spec.Interval.Duration
	}
	if reconcileInterval <= 0 {
		return "", 0, errors.New("interval must be positive")
	}
	if len(ip.Spec.IPSources) == 0 {
		return "", 0, errors.New("IP sources are required for dynamic IPs")
	}
	// Shuffle a copy of the configured sources so we don't mutate the spec.
	ipSources := ip.Spec.DeepCopy().IPSources
	rand.Shuffle(len(ipSources), func(i, j int) {
		ipSources[i], ipSources[j] = ipSources[j], ipSources[i]
	})
	var ipSourceError error
	for _, source := range ipSources {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		response, err := r.getIPSource(ctx, source)
		if err != nil {
			ipSourceError = err
			continue
		}
		return response, reconcileInterval, nil
	}
	if ipSourceError != nil {
		return "", 0, ipSourceError
	}
	return "", 0, errors.New("IP sources are required for dynamic IPs")
}

const (
	maxIPSourceBytes        = 1 << 20
	sourceURLAnnotation     = "cloudflare-operator.io/ip-source-url"
	sourceHeadersAnnotation = "cloudflare-operator.io/ip-source-headers"
)

// Reuse connection pools across reconciles. The insecure pool is used only for
// explicitly configured sources that do not receive Secret-backed headers.
var insecureSourceTransport = &http.Transport{
	Proxy:               http.ProxyFromEnvironment,
	MaxIdleConns:        100,
	IdleConnTimeout:     90 * time.Second,
	TLSHandshakeTimeout: 10 * time.Second,
	TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
}

func (r *IPReconciler) getIPSource(ctx context.Context, source cloudflareoperatoriov1.IPSpecIPSources) (string, error) {
	parsed, err := url.Parse(source.URL)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return "", errors.New("IP source URL must be an absolute http or https URL")
	}
	timeout := r.HTTPClientTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, source.RequestMethod, source.URL, bytes.NewBufferString(source.RequestBody))
	if err != nil {
		return "", errors.New("invalid IP source request")
	}
	if source.RequestHeaders != nil {
		var headers map[string]string
		if err := json.Unmarshal(source.RequestHeaders.Raw, &headers); err != nil {
			return "", errors.New("IP source request headers must be a map of strings")
		}
		for key, value := range headers {
			req.Header.Set(key, value)
		}
	}
	httpClient := &http.Client{Transport: r.transport}
	if source.InsecureSkipVerify {
		httpClient.Transport = insecureSourceTransport
	}
	if ref := source.RequestHeadersSecretRef; ref.Name != "" || ref.Namespace != "" {
		if parsed.Scheme != "https" || source.InsecureSkipVerify || parsed.User != nil || parsed.Fragment != "" {
			return "", errors.New("an IP source using a Secret requires verified HTTPS without userinfo or fragments")
		}
		if err := r.addSecretHeaders(ctx, req, source); err != nil {
			return "", err
		}
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	req.Header.Set("User-Agent", "cloudflare-operator")
	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("IP source request failed")
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "Closing IP source response")
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("IP source returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxIPSourceBytes+1))
	if err != nil {
		return "", errors.New("reading IP source response failed")
	}
	if len(body) > maxIPSourceBytes {
		return "", errors.New("IP source response exceeds 1 MiB")
	}
	return extractIPAddress(ctx, body, source)
}

func (r *IPReconciler) addSecretHeaders(ctx context.Context, req *http.Request, source cloudflareoperatoriov1.IPSpecIPSources) error {
	ref := source.RequestHeadersSecretRef
	if ref.Namespace == "" || ref.Name == "" {
		return errors.New("requestHeadersSecretRef requires a namespace and name")
	}
	secret := &corev1.Secret{}
	// Read the authorization and the authorized values from the same current Secret.
	reader := r.secretReader
	if reader == nil {
		reader = r.Client
	}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, secret); err != nil {
		return fmt.Errorf("failed to get IP source header Secret: %w", err)
	}
	if secret.Annotations[sourceURLAnnotation] != source.URL {
		return errors.New("header Secret does not authorize this IP source URL")
	}
	for key := range strings.SplitSeq(secret.Annotations[sourceHeadersAnnotation], ",") {
		key = strings.TrimSpace(key)
		value, ok := secret.Data[key]
		if key == "" || !ok {
			return errors.New("header Secret must list existing header keys in " + sourceHeadersAnnotation)
		}
		req.Header.Set(key, string(value))
	}
	return nil
}

func extractIPAddress(ctx context.Context, response []byte, source cloudflareoperatoriov1.IPSpecIPSources) (string, error) {
	extracted := string(response)
	if source.ResponseJQFilter != "" {
		var input any
		if err := json.Unmarshal(response, &input); err != nil {
			return "", errors.New("IP source returned invalid JSON")
		}
		jq, err := gojq.Parse(source.ResponseJQFilter)
		if err != nil {
			return "", errors.New("invalid IP source jq filter")
		}
		result, ok := jq.RunWithContext(ctx, input).Next()
		if !ok {
			return "", errors.New("IP source jq filter returned no results")
		}
		if _, failed := result.(error); failed {
			return "", errors.New("IP source jq filter failed")
		}
		extracted = fmt.Sprint(result)
	}
	if source.PostProcessingRegex != "" {
		re, err := regexp.Compile(source.PostProcessingRegex)
		if err != nil {
			return "", errors.New("invalid IP source regular expression")
		}
		match := re.FindStringSubmatch(extracted)
		if len(match) < 2 {
			return "", errors.New("IP source regular expression returned no capture")
		}
		extracted = match[1]
	}
	extracted = strings.TrimSpace(extracted)
	if net.ParseIP(extracted) == nil {
		return "", errors.New("IP source response does not contain a valid IP address")
	}
	return extracted, nil
}
