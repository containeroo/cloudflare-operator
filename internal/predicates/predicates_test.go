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

package predicates

import (
	"testing"

	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"sigs.k8s.io/controller-runtime/pkg/client"

	cloudflareoperatoriov1 "github.com/containeroo/cloudflare-operator/api/v1"
	networkingv1 "k8s.io/api/networking/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestDNSHostPredicate(t *testing.T) {
	p := DNSHostPredicate{}
	for _, tc := range []struct {
		kind  string
		owner func(string) client.Object
	}{
		{"Ingress", func(host string) client.Object {
			return &networkingv1.Ingress{Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: host}}}}
		}},
		{"HTTPRoute", func(host string) client.Object {
			return &gatewayv1.HTTPRoute{Spec: gatewayv1.HTTPRouteSpec{Hostnames: []gatewayv1.Hostname{gatewayv1.Hostname(host)}}}
		}},
		{"TLSRoute", func(host string) client.Object {
			return &gatewayv1.TLSRoute{Spec: gatewayv1.TLSRouteSpec{Hostnames: []gatewayv1.Hostname{gatewayv1.Hostname(host)}}}
		}},
		{"GRPCRoute", func(host string) client.Object {
			return &gatewayv1.GRPCRoute{Spec: gatewayv1.GRPCRouteSpec{Hostnames: []gatewayv1.Hostname{gatewayv1.Hostname(host)}}}
		}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			g := NewWithT(t)
			const content = "cloudflare-operator.io/content"
			old := tc.owner("example.org")
			g.Expect(p.Create(event.CreateEvent{Object: old})).To(BeFalse())
			old.SetAnnotations(map[string]string{content: "192.0.2.1"})
			g.Expect(p.Create(event.CreateEvent{Object: old})).To(BeTrue())
			for _, change := range []struct {
				host        string
				annotations map[string]string
				want        bool
			}{
				{"other.example.org", old.GetAnnotations(), true},
				{"example.org", map[string]string{content: "192.0.2.2"}, true},
				{"example.org", nil, true},
				{"EXAMPLE.org.", map[string]string{content: "192.0.2.1", "unrelated": "change"}, false},
			} {
				next := tc.owner(change.host)
				next.SetAnnotations(change.annotations)
				g.Expect(p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: next})).To(Equal(change.want))
			}
		})
	}
}

func TestIPAddressChangedPredicate(t *testing.T) {
	g := NewWithT(t)

	oldIP := &cloudflareoperatoriov1.IP{
		Status: cloudflareoperatoriov1.IPStatus{
			Address: "1.1.1.1",
		},
	}

	newIP := &cloudflareoperatoriov1.IP{
		Status: cloudflareoperatoriov1.IPStatus{
			Address: "2.2.2.2",
		},
	}

	predicate := IPAddressChangedPredicate{}
	result := predicate.Update(event.UpdateEvent{ObjectOld: oldIP, ObjectNew: newIP})

	g.Expect(result).To(BeTrue())
}
