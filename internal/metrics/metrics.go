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

package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	k8smetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const labelName = "name"

var (
	AccountFailureCounter = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "cloudflare_operator_account_status",
			Help: "Cloudflare account status",
		},
		[]string{labelName},
	)
	DnsRecordFailureCounter = newStatusGauge(
		prometheus.GaugeOpts{
			Name: "cloudflare_operator_dns_record_status",
			Help: "Cloudflare DNS records status",
		},
		[]string{"namespace", labelName, "record_name"},
	)
	IpFailureCounter = newStatusGauge(
		prometheus.GaugeOpts{
			Name: "cloudflare_operator_ip_status",
			Help: "IPs status",
		},
		[]string{labelName, "ip_type"},
	)
	ZoneFailureCounter = newStatusGauge(
		prometheus.GaugeOpts{
			Name: "cloudflare_operator_zone_status",
			Help: "Cloudflare zones status",
		},
		[]string{labelName, "zone_name"},
	)
)

func init() {
	k8smetrics.Registry.MustRegister(AccountFailureCounter, DnsRecordFailureCounter, IpFailureCounter, ZoneFailureCounter)
}

// statusGauge retains the last mutable label for each Kubernetes object.
type statusGauge struct {
	*prometheus.GaugeVec
	namespaced bool
	mu         sync.Mutex
	variants   map[types.NamespacedName]string
}

func newStatusGauge(opts prometheus.GaugeOpts, labels []string) *statusGauge {
	return &statusGauge{GaugeVec: prometheus.NewGaugeVec(opts, labels), namespaced: labels[0] == "namespace", variants: make(map[types.NamespacedName]string)}
}

func (g *statusGauge) labels(key types.NamespacedName, variant string) []string {
	if g.namespaced {
		return []string{key.Namespace, key.Name, variant}
	}
	return []string{key.Name, variant}
}

func (g *statusGauge) SetStatus(key types.NamespacedName, variant string, value float64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if previous, ok := g.variants[key]; ok && previous != variant {
		g.DeleteLabelValues(g.labels(key, previous)...)
	}
	g.variants[key] = variant
	g.WithLabelValues(g.labels(key, variant)...).Set(value)
}

func (g *statusGauge) Forget(key types.NamespacedName) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if variant, ok := g.variants[key]; ok {
		g.DeleteLabelValues(g.labels(key, variant)...)
		delete(g.variants, key)
	}
}
