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

package v1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type DNSRecordSpecIPRef struct {
	// Name of the IP object
	// +optional
	Name string `json:"name,omitempty"`
}

// DNSRecordSpec defines the desired state of DNSRecord
// +kubebuilder:validation:XValidation:rule="!has(self.proxied) || !self.proxied || !has(self.type) || self.type in ['A','AAAA','CNAME'] || (oldSelf.hasValue() && has(oldSelf.value().proxied) && oldSelf.value().proxied && has(oldSelf.value().type) && oldSelf.value().type == self.type)",optionalOldSelf=true,message="only A, AAAA and CNAME records can be proxied"
// +kubebuilder:validation:XValidation:rule="!has(self.ttl) || self.ttl == 1 || (has(self.proxied) && !self.proxied) || (has(self.type) && !(self.type in ['A','AAAA','CNAME']))",message="proxied records require automatic TTL (1)"
type DNSRecordSpec struct {
	// DNS record name (e.g. example.com)
	// +kubebuilder:validation:MaxLength=255
	Name string `json:"name"`
	// Reference to the Account used for this DNS record. When omitted, the
	// operator falls back to the owning Zone account, then to the only Account
	// in the cluster.
	// +optional
	AccountRef AccountRef `json:"accountRef,omitempty"`
	// DNS record content (e.g. 127.0.0.1)
	// +optional
	Content string `json:"content,omitempty"`
	// Reference to an IP object
	// +optional
	IPRef DNSRecordSpecIPRef `json:"ipRef,omitempty"`
	// DNS record type
	// +kubebuilder:default=A
	// +optional
	Type string `json:"type,omitempty"`
	// Whether the record is receiving the performance and security benefits of Cloudflare
	// Defaults to true for A, AAAA and CNAME. Other types are DNS-only.
	// +optional
	Proxied *bool `json:"proxied,omitempty"`
	// Time to live, in seconds, of the DNS record. Use 1 for automatic, or 60–86400 (30–86400 on Enterprise zones).
	// +kubebuilder:validation:XValidation:rule="self == 1 || self >= 30",message="TTL must be automatic (1) or at least 30 seconds"
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=86400
	// +kubebuilder:default=1
	// +optional
	TTL int `json:"ttl,omitempty"`
	// Data holds arbitrary key-value pairs used to further configure the DNS record
	// +optional
	Data *apiextensionsv1.JSON `json:"data,omitempty"`
	// Priority for MX and URI records, defaulting to zero when omitted. Other record types ignore this field; use data.priority for SRV.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Priority *uint16 `json:"priority,omitempty"`
	// Comments or notes about the DNS record. This field has no effect on DNS responses.
	// +kubebuilder:validation:MaxLength=100
	// +optional
	Comment string `json:"comment,omitempty"`
	// Interval to check DNSRecord
	// +kubebuilder:default="5m"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]*)?|\.[0-9]+)(ns|us|µs|μs|ms|s|m|h)(([0-9]+(\.[0-9]*)?|\.[0-9]+)(ns|us|µs|μs|ms|s|m|h))*$`
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="interval must be a valid positive Go duration"
	// +optional
	Interval metav1.Duration `json:"interval,omitempty"`
}

// DNSBinding identifies an individual Cloudflare record across spec changes.
type DNSBinding struct {
	ZoneID      string `json:"zoneID"`
	AccountName string `json:"accountName"`
	RecordID    string `json:"recordID,omitempty"`
}

// DNSRecordStatus defines the observed state of DNSRecord
type DNSRecordStatus struct {
	// Pending identifies the destination before creating a record with this object's UID as its temporary comment.
	Pending *DNSBinding `json:"pending,omitempty"`
	// Previous is retained until the replacement is synced and the former record is deleted.
	Previous *DNSBinding `json:"previous,omitempty"`
	// Conditions contains the different condition statuses for the DNSRecord object.
	// +optional
	Conditions []metav1.Condition `json:"conditions"`
	// Cloudflare DNS record ID
	// +optional
	RecordID string `json:"recordID,omitempty"`
	// ZoneID is the remote zone containing RecordID, retained for cleanup after spec changes.
	// +optional
	ZoneID string `json:"zoneID,omitempty"`
	// AccountName is the Account used to manage RecordID.
	// +optional
	AccountName string `json:"accountName,omitempty"`
}

const (
	IPRefIndexKey       string = ".spec.ipRef.name"
	OwnerRefUIDIndexKey string = ".metadata.ownerReferences.uid"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// DNSRecord is the Schema for the dnsrecords API
// +kubebuilder:printcolumn:name="Record Name",type="string",JSONPath=".spec.name"
// +kubebuilder:printcolumn:name="Type",type="string",JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="Content",type="string",JSONPath=".spec.content",priority=1
// +kubebuilder:printcolumn:name="Proxied",type="boolean",JSONPath=".spec.proxied",priority=1
// +kubebuilder:printcolumn:name="TTL",type="integer",JSONPath=".spec.ttl",priority=1
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type == "Ready")].status`
type DNSRecord struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DNSRecordSpec   `json:"spec,omitempty"`
	Status DNSRecordStatus `json:"status,omitempty"`
}

// GetConditions returns the status conditions of the object.
func (in *DNSRecord) GetConditions() []metav1.Condition {
	return in.Status.Conditions
}

// SetConditions sets the status conditions on the object.
func (in *DNSRecord) SetConditions(conditions []metav1.Condition) {
	in.Status.Conditions = conditions
}

// +kubebuilder:object:root=true

// DNSRecordList contains a list of DNSRecord
type DNSRecordList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DNSRecord `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DNSRecord{}, &DNSRecordList{})
}
