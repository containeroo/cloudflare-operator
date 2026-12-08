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
	"maps"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	cloudflareoperatoriov1 "github.com/containeroo/cloudflare-operator/api/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// DNSHostPredicate watches changes to the DNS configuration of an Ingress or Gateway route.
type DNSHostPredicate struct{ predicate.Funcs }

func hasRequiredDNSAnnotations(a map[string]string) bool {
	return a["cloudflare-operator.io/content"] != "" || a["cloudflare-operator.io/ip-ref"] != ""
}

func (DNSHostPredicate) Create(e event.CreateEvent) bool {
	return hasRequiredDNSAnnotations(e.Object.GetAnnotations())
}

func (DNSHostPredicate) Update(e event.UpdateEvent) bool {
	old, next := e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations()
	if !hasRequiredDNSAnnotations(next) {
		return hasRequiredDNSAnnotations(old)
	}
	for _, key := range [...]string{"content", "ip-ref", "account-ref", "proxied", "ttl", "type", "interval", "comment"} {
		if old["cloudflare-operator.io/"+key] != next["cloudflare-operator.io/"+key] {
			return true
		}
	}
	return !maps.Equal(Hostnames(e.ObjectOld), Hostnames(e.ObjectNew))
}

func (DNSHostPredicate) Delete(event.DeleteEvent) bool { return false }

// Hostnames returns the distinct DNS names requested by a supported owner.
func Hostnames(o client.Object) map[string]struct{} {
	hosts := make(map[string]struct{})
	add := func(host string) {
		if host = strings.ToLower(strings.TrimSuffix(host, ".")); host != "" {
			hosts[host] = struct{}{}
		}
	}
	var names []gatewayv1.Hostname
	switch owner := o.(type) {
	case *networkingv1.Ingress:
		for _, rule := range owner.Spec.Rules {
			add(rule.Host)
		}
	case *gatewayv1.HTTPRoute:
		names = owner.Spec.Hostnames
	case *gatewayv1.TLSRoute:
		names = owner.Spec.Hostnames
	case *gatewayv1.GRPCRoute:
		names = owner.Spec.Hostnames
	}
	for _, name := range names {
		add(string(name))
	}
	return hosts
}

// IPAddressChangedPredicate detects if an Ingress object has a change in the IP address.
type IPAddressChangedPredicate struct {
	predicate.Funcs
}

func (IPAddressChangedPredicate) Update(e event.UpdateEvent) bool {
	oldObj := e.ObjectOld.(*cloudflareoperatoriov1.IP)
	newObj := e.ObjectNew.(*cloudflareoperatoriov1.IP)

	return oldObj.Status.Address != newObj.Status.Address
}
