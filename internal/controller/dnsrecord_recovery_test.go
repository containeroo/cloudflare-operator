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
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/dns"
	api "github.com/containeroo/cloudflare-operator/api/v1"
	"github.com/containeroo/cloudflare-operator/test/cloudflarefake"
	"github.com/fluxcd/pkg/runtime/conditions"
	. "github.com/onsi/gomega"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestDNSRecordLostBindingPatch(t *testing.T) {
	for _, action := range []string{"edit", "delete"} {
		t.Run(action, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			server := httptest.NewServer(cloudflarefake.New())
			t.Cleanup(server.Close)
			t.Setenv("CLOUDFLARE_BASE_URL", server.URL)
			provider := newCloudflareClient("fixture")
			zone := regressionZone()
			zone.Spec.Name, zone.Status.ID = cloudflarefake.ZoneName, cloudflarefake.ZoneID
			secret, account := newTestAccountObjects("fixture")
			obj := &api.DNSRecord{
				ObjectMeta: metav1.ObjectMeta{Name: "recover", UID: "a-unique-object-uid", Namespace: testDefaultNamespace, Finalizers: []string{api.CloudflareOperatorFinalizer}},
				Spec:       api.DNSRecordSpec{Name: testDNSRecordHost, Type: "A", Content: testIPv4Address, TTL: 1, Comment: "user-defined comment"},
			}
			lost := errors.New("binding patch failed")
			failOnce := true
			kube := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(obj, zone, secret, account).
				WithStatusSubresource(obj).WithIndex(obj, recordIDIndex, boundIDs).
				WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if failOnce && o.(*api.DNSRecord).Status.RecordID != "" {
						failOnce = false
						return lost
					}
					return c.SubResource(sub).Patch(ctx, o, patch, opts...)
				}}).Build()
			r := &DNSRecordReconciler{Client: kube, APIReader: kube, RetryInterval: time.Second}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
			// The first reconcile persists intent. The second reaches the provider
			// and loses the patch that would have linked the resulting remote ID.
			_, err := r.Reconcile(ctx, req)
			g.Expect(err).NotTo(HaveOccurred())
			_, err = r.Reconcile(ctx, req)
			g.Expect(errors.Is(err, lost)).To(BeTrue())
			g.Expect(kube.Get(ctx, req.NamespacedName, obj)).To(Succeed())
			g.Expect(obj.Status.Pending).NotTo(BeNil())
			g.Expect(obj.Status.RecordID).To(BeEmpty())
			remote, err := listCloudflareDNSRecords(ctx, provider, cloudflarefake.ZoneID, dns.RecordListParams{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(remote).To(HaveLen(1))
			id := remote[0].ID
			g.Expect(remote[0].Comment).To(Equal(creationCommentPrefix + string(obj.UID)))
			if action == "edit" {
				obj.Spec.Name = "renamed." + cloudflarefake.ZoneName
				obj.Spec.Content = testAlternateIPv4Address
				g.Expect(kube.Update(ctx, obj)).To(Succeed())
			} else {
				g.Expect(kube.Delete(ctx, obj)).To(Succeed())
			}
			for range 4 {
				_, err = r.Reconcile(ctx, req)
				g.Expect(err).NotTo(HaveOccurred())
			}
			remote, err = listCloudflareDNSRecords(ctx, provider, cloudflarefake.ZoneID, dns.RecordListParams{})
			g.Expect(err).NotTo(HaveOccurred())
			err = kube.Get(ctx, req.NamespacedName, obj)
			if action == "delete" {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
				g.Expect(remote).To(BeEmpty())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(conditions.IsReady(obj)).To(BeTrue())
			g.Expect(obj.Status.RecordID).To(Equal(id))
			g.Expect(obj.Status.Pending).To(BeNil())
			g.Expect(remote).To(HaveLen(1))
			g.Expect(remote[0].ID).To(Equal(id))
			g.Expect(remote[0].Name).To(Equal(obj.Spec.Name))
			g.Expect(remote[0].Content).To(Equal(obj.Spec.Content))
			g.Expect(remote[0].Comment).To(Equal(obj.Spec.Comment))
		})
	}
}

func TestRejectedDNSRecordPreservesBinding(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*api.DNSRecord, *api.Zone) []client.Object
	}{
		{"zone namespace policy", func(_ *api.DNSRecord, z *api.Zone) []client.Object {
			z.Spec.AllowedNamespaces = []string{"another-namespace"}
			return nil
		}},
		{"zone status from previous generation", func(_ *api.DNSRecord, z *api.Zone) []client.Object { z.Generation++; return nil }},
		{"ambiguous zones with explicit account", func(rec *api.DNSRecord, z *api.Zone) []client.Object {
			rec.Spec.AccountRef.Name = testAccountName
			z.Spec.AccountRef.Name = testAccountName
			dup := z.DeepCopy()
			dup.Name = "second-zone"
			dup.Status.ID = "second-id"
			return []client.Object{dup}
		}},
		{"invalid TTL during zone migration", func(rec *api.DNSRecord, z *api.Zone) []client.Object {
			rec.Spec.TTL = 2
			z.Status.ID = regressionNewZoneID
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			zone := regressionZone()
			secret, account := newTestAccountObjects("fixture")
			record := &api.DNSRecord{ObjectMeta: metav1.ObjectMeta{Name: "denied", Namespace: testDefaultNamespace, Finalizers: []string{api.CloudflareOperatorFinalizer}},
				Spec:   api.DNSRecordSpec{Name: regressionDNSName, Type: "A", Content: testIPv4Address, TTL: 1},
				Status: api.DNSRecordStatus{ZoneID: zone.Status.ID, AccountName: testAccountName, RecordID: testBoundRecordID},
			}
			objects := append([]client.Object{zone, record, secret, account}, tc.configure(record, zone)...)
			kube := fake.NewClientBuilder().WithScheme(newTestScheme()).WithStatusSubresource(record).WithIndex(record, recordIDIndex, boundIDs).WithObjects(objects...).Build()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				t.Errorf("rejected record contacted provider: %s %s", req.Method, req.URL.Path)
				w.WriteHeader(http.StatusForbidden)
			}))
			t.Cleanup(server.Close)
			t.Setenv("CLOUDFLARE_BASE_URL", server.URL)
			r := &DNSRecordReconciler{Client: kube, APIReader: kube, RetryInterval: time.Second}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(record)}
			_, err := r.Reconcile(t.Context(), req)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(kube.Get(t.Context(), req.NamespacedName, record)).To(Succeed())
			g.Expect(conditions.Get(record, api.ConditionTypeReady)).NotTo(BeNil())
			g.Expect(conditions.IsReady(record)).To(BeFalse())
			g.Expect(record.Status.RecordID).To(Equal(testBoundRecordID))
			g.Expect(record.Status.ZoneID).To(Equal(testRemoteZoneID))
			g.Expect(record.Status.Pending).To(BeNil())
			g.Expect(record.Status.Previous).To(BeNil())
		})
	}
}

func TestDNSNormalizedAdoptionAndSteadyState(t *testing.T) {
	for _, tc := range []struct {
		kind, content, remoteContent string
		data                         *extv1.JSON
		remoteData                   any
	}{
		{kind: dnsTypeAAAA, content: "2001:0db8:0000:0000:0000:0000:0000:0001", remoteContent: "2001:db8::1"},
		{kind: testRecordTypeTXT, content: "one two", remoteContent: `"one " "two"`},
		{kind: "TLSA", data: &extv1.JSON{Raw: []byte(`{"usage":3,"selector":1,"matching_type":1,"certificate":"aabb"}`)}, remoteContent: "3 1 1 aabb", remoteData: map[string]any{"usage": 3, "selector": 1, "matching_type": 1, "certificate": "aabb"}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			g := NewWithT(t)
			desired := api.DNSRecordSpec{Type: tc.kind, Name: regressionDNSName, Content: tc.content, Data: tc.data, Proxied: new(bool)}
			remote := dns.RecordResponse{ID: testBoundRecordID, Type: dns.RecordResponseType(tc.kind), Name: regressionDNSName, Content: tc.remoteContent, Data: tc.remoteData, TTL: 1}
			match, err := findExistingRecordForAdoption(desired, []dns.RecordResponse{remote}, nil)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(match.ID).To(Equal(testBoundRecordID))
			g.Expect((&DNSRecordReconciler{}).compareDNSRecord(desired, remote)).To(BeTrue())
		})
	}
}

func TestLegacyDNSRecordMissingFromSelectedZoneRetainsID(t *testing.T) {
	g := NewWithT(t)
	server := httptest.NewServer(cloudflarefake.New())
	t.Cleanup(server.Close)
	t.Setenv("CLOUDFLARE_BASE_URL", server.URL)
	zone := regressionZone()
	zone.Spec.Name, zone.Status.ID = cloudflarefake.ZoneName, cloudflarefake.ZoneID
	secret, account := newTestAccountObjects("fixture")
	record := &api.DNSRecord{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: testDefaultNamespace, Finalizers: []string{api.CloudflareOperatorFinalizer}},
		Spec:       api.DNSRecordSpec{Name: testDNSRecordHost, Type: "A", Content: testIPv4Address},
		Status:     api.DNSRecordStatus{RecordID: "unverified-id-in-original-zone"},
	}
	kube := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(record, zone, secret, account).WithStatusSubresource(record).WithIndex(record, recordIDIndex, boundIDs).Build()
	r := &DNSRecordReconciler{Client: kube, APIReader: kube, RetryInterval: time.Second}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(record)}
	for range 3 {
		_, _ = r.Reconcile(t.Context(), req)
	}
	persisted := &api.DNSRecord{}
	g.Expect(kube.Get(t.Context(), req.NamespacedName, persisted)).To(Succeed())
	g.Expect(conditions.IsReady(persisted)).To(BeFalse())
	g.Expect(persisted.Status.RecordID).To(Equal(record.Status.RecordID))
	g.Expect(persisted.Status.Pending).To(BeNil())
	remote, err := listCloudflareDNSRecords(t.Context(), newCloudflareClient("fixture"), cloudflarefake.ZoneID, dns.RecordListParams{})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(remote).To(BeEmpty())
}
