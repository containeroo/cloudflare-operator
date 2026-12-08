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

package main

import (
	"crypto/tls"
	"errors"
	"flag"
	"os"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	cloudflareoperatoriov1 "github.com/containeroo/cloudflare-operator/api/v1"
	"github.com/containeroo/cloudflare-operator/internal/controller"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

var Version = "dev"

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(cloudflareoperatoriov1.AddToScheme(scheme))
	utilruntime.Must(gatewayv1.Install(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	var (
		metricsAddr                   string
		metricsCertPath               string
		requireNamespacePolicy        bool
		enableLeaderElection          bool
		probeAddr                     string
		secureMetrics                 bool
		enableHTTP2                   bool
		retryInterval                 time.Duration
		ipReconcilerHTTPClientTimeout time.Duration
		defaultReconcileInterval      time.Duration
		enableGatewayAPI              bool
		ctx                           = ctrl.SetupSignalHandler()
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"Directory containing tls.crt and tls.key for the HTTPS metrics endpoint")
	flag.BoolVar(&requireNamespacePolicy, "require-zone-namespace-policy", false,
		"Only reconcile DNS records in zones with an explicit allowedNamespaces policy")
	flag.BoolVar(&secureMetrics, "metrics-secure", false,
		"Serve metrics over HTTPS with Kubernetes token authentication and authorization")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.DurationVar(&ipReconcilerHTTPClientTimeout, "ip-reconciler-http-client-timeout", 10*time.Second,
		"The HTTP client timeout for the IP reconciler")
	flag.DurationVar(&retryInterval, "retry-interval", 10*time.Second, "The interval at which to retry failed operations")
	flag.DurationVar(&defaultReconcileInterval, "default-reconcile-interval", 5*time.Minute,
		"The default interval at which to reconcile resources")
	flag.BoolVar(&enableGatewayAPI, "enable-gateway-api", false,
		"Enable reconciliation for Gateway API HTTPRoute, TLSRoute and GRPCRoute resources")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	if retryInterval <= 0 || defaultReconcileInterval <= 0 || ipReconcilerHTTPClientTimeout <= 0 {
		setupLog.Error(errors.New("intervals and IP HTTP timeout must be positive"), "Invalid configuration")
		os.Exit(1)
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancelation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	tlsOpts := []func(*tls.Config){}
	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	webhookServer := webhook.NewServer(webhook.Options{
		TLSOpts: tlsOpts,
	})

	metricsOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		CertDir:       metricsCertPath,
		TLSOpts:       tlsOpts,
	}
	if secureMetrics {
		metricsOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsOptions,
		WebhookServer:                 webhookServer,
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                enableLeaderElection,
		LeaderElectionID:              "447b530a.cloudflare-operator.io",
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err = (&controller.AccountReconciler{
		Client:        mgr.GetClient(),
		RetryInterval: retryInterval,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Account")
		os.Exit(1)
	}
	if err = (&controller.ZoneReconciler{
		Client:        mgr.GetClient(),
		RetryInterval: retryInterval,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Zone")
		os.Exit(1)
	}
	if err = (&controller.IPReconciler{
		Client:                   mgr.GetClient(),
		HTTPClientTimeout:        ipReconcilerHTTPClientTimeout,
		RetryInterval:            retryInterval,
		DefaultReconcileInterval: defaultReconcileInterval,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "IP")
		os.Exit(1)
	}
	if err = (&controller.IngressReconciler{
		Client:                   mgr.GetClient(),
		Scheme:                   mgr.GetScheme(),
		RetryInterval:            retryInterval,
		DefaultReconcileInterval: defaultReconcileInterval,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Ingress")
		os.Exit(1)
	}
	if enableGatewayAPI {
		availableGatewayAPIKinds := make(map[string]struct{})
		for _, kind := range []string{"HTTPRoute", "TLSRoute", "GRPCRoute"} {
			_, restMappingErr := mgr.GetRESTMapper().RESTMapping(
				schema.GroupKind{Group: gatewayv1.GroupVersion.Group, Kind: kind},
				gatewayv1.GroupVersion.Version,
			)
			if restMappingErr != nil {
				if meta.IsNoMatchError(restMappingErr) {
					setupLog.Info("gateway API CRD not found; skipping controller", "kind", kind)
					continue
				}
				setupLog.Error(restMappingErr, "unable to discover gateway API CRD", "kind", kind)
				os.Exit(1)
			}
			availableGatewayAPIKinds[kind] = struct{}{}
		}
		if len(availableGatewayAPIKinds) == 0 {
			setupLog.Error(errors.New("no Gateway API route CRDs found"), "install Gateway API or disable --enable-gateway-api")
			os.Exit(1)
		}
		if _, ok := availableGatewayAPIKinds["HTTPRoute"]; ok {
			if err = (&controller.HTTPRouteReconciler{
				Client:                   mgr.GetClient(),
				Scheme:                   mgr.GetScheme(),
				RetryInterval:            retryInterval,
				DefaultReconcileInterval: defaultReconcileInterval,
			}).SetupWithManager(mgr); err != nil {
				setupLog.Error(err, "unable to create controller", "controller", "HTTPRoute")
				os.Exit(1)
			}
		}
		if _, ok := availableGatewayAPIKinds["TLSRoute"]; ok {
			if err = (&controller.TLSRouteReconciler{
				Client:                   mgr.GetClient(),
				Scheme:                   mgr.GetScheme(),
				RetryInterval:            retryInterval,
				DefaultReconcileInterval: defaultReconcileInterval,
			}).SetupWithManager(mgr); err != nil {
				setupLog.Error(err, "unable to create controller", "controller", "TLSRoute")
				os.Exit(1)
			}
		}
		if _, ok := availableGatewayAPIKinds["GRPCRoute"]; ok {
			if err = (&controller.GRPCRouteReconciler{
				Client:                   mgr.GetClient(),
				Scheme:                   mgr.GetScheme(),
				RetryInterval:            retryInterval,
				DefaultReconcileInterval: defaultReconcileInterval,
			}).SetupWithManager(mgr); err != nil {
				setupLog.Error(err, "unable to create controller", "controller", "GRPCRoute")
				os.Exit(1)
			}
		}
	}
	if err = (&controller.DNSRecordReconciler{
		RequireNamespacePolicy: requireNamespacePolicy,
		Client:                 mgr.GetClient(),
		RetryInterval:          retryInterval,
	}).SetupWithManager(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "DNSRecord")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting cloudflare-operator " + Version)
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
