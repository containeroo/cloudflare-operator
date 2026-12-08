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
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"net/netip"
	"slices"
	"strconv"
	"sync"

	cf "github.com/cloudflare/cloudflare-go/v7"
	"github.com/fluxcd/pkg/runtime/conditions"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/cloudflare/cloudflare-go/v7/dns"
	cloudflareoperatoriov1 "github.com/containeroo/cloudflare-operator/api/v1"
	intconditions "github.com/containeroo/cloudflare-operator/internal/conditions"

	"github.com/containeroo/cloudflare-operator/internal/metrics"
	intpredicates "github.com/containeroo/cloudflare-operator/internal/predicates"
)

// DNSRecordReconciler reconciles a DNSRecord object
type DNSRecordReconciler struct {
	client.Client
	APIReader              client.Reader
	RequireNamespacePolicy bool

	RetryInterval time.Duration
}

// SetupWithManager sets up the controller with the Manager.
func (r *DNSRecordReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	r.APIReader = mgr.GetAPIReader()
	if err := mgr.GetFieldIndexer().IndexField(ctx, &cloudflareoperatoriov1.DNSRecord{}, recordIDIndex, boundIDs); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &cloudflareoperatoriov1.DNSRecord{}, zoneSuffixIndex, zoneSuffixes); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &cloudflareoperatoriov1.DNSRecord{}, cloudflareoperatoriov1.IPRefIndexKey,
		func(o client.Object) []string {
			dnsRecord := o.(*cloudflareoperatoriov1.DNSRecord)
			return []string{dnsRecord.Spec.IPRef.Name}
		}); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &cloudflareoperatoriov1.DNSRecord{}, cloudflareoperatoriov1.OwnerRefUIDIndexKey,
		ownerUIDs,
	); err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&cloudflareoperatoriov1.DNSRecord{}, builder.WithPredicates(intpredicates.ResourceChanged{})).
		Watches(&cloudflareoperatoriov1.Zone{}, handler.EnqueueRequestsFromMapFunc(r.requestsForZoneChange)).
		Watches(&cloudflareoperatoriov1.IP{}, handler.EnqueueRequestsFromMapFunc(r.requestsForIPChange), builder.WithPredicates(intpredicates.IPAddressChangedPredicate{})).
		Watches(&cloudflareoperatoriov1.Account{}, handler.EnqueueRequestsFromMapFunc(r.requestsForAccountChange)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.requestsForAccountSecretChange)).
		Complete(r)
}

// +kubebuilder:rbac:groups=cloudflare-operator.io,resources=dnsrecords,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cloudflare-operator.io,resources=dnsrecords/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cloudflare-operator.io,resources=dnsrecords/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *DNSRecordReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	bindingMu.RLock()
	defer bindingMu.RUnlock()
	record := &cloudflareoperatoriov1.DNSRecord{}
	if err := r.Get(ctx, req.NamespacedName, record); err != nil {
		if apierrors.IsNotFound(err) {
			metrics.DnsRecordFailureCounter.Forget(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	deleting := !record.DeletionTimestamp.IsZero()
	if !deleting {
		if changed, err := setFinalizer(ctx, r.Client, record, true); changed || err != nil {
			return ctrl.Result{RequeueAfter: time.Second}, err
		}
	} else if !controllerutil.ContainsFinalizer(record, cloudflareoperatoriov1.CloudflareOperatorFinalizer) {
		return ctrl.Result{}, nil
	}

	statusCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	before := record.DeepCopy()
	defer func() {
		// Removing the finalizer may already have deleted this object.
		if !deleting || controllerutil.ContainsFinalizer(record, cloudflareoperatoriov1.CloudflareOperatorFinalizer) {
			persistStatus(statusCtx, r.Client, before, record, &retErr)
		}
	}()
	if deleting && (record.Status.ZoneID != "" || record.Status.RecordID == "") {
		return r.finalize(ctx, nil, record)
	}
	var zones cloudflareoperatoriov1.ZoneList
	if err := r.List(ctx, &zones); err != nil {
		return ctrl.Result{}, err
	}
	zone, err := selectZone(record, zones.Items)
	if err != nil {
		intconditions.MarkFalse(record, err)
		return ctrl.Result{RequeueAfter: r.RetryInterval}, nil
	}
	if deleting {
		return r.finalize(ctx, zone, record)
	}
	return r.reconcileDNSRecord(ctx, record, zone)
}

const dnsTypeAAAA = "AAAA"

const creationCommentPrefix = "cloudflare-operator:pending:"

var bindingMu sync.RWMutex

func namespaceAllowed(zone *cloudflareoperatoriov1.Zone, namespace string, required bool) bool {
	allowed := zone.Spec.AllowedNamespaces
	return (len(allowed) == 0 && !required) || slices.Contains(allowed, "*") || slices.Contains(allowed, namespace)
}

func (r *DNSRecordReconciler) reconcileDNSRecord(ctx context.Context, record *cloudflareoperatoriov1.DNSRecord, zone *cloudflareoperatoriov1.Zone) (ctrl.Result, error) {
	retry := ctrl.Result{RequeueAfter: r.RetryInterval}
	next := ctrl.Result{RequeueAfter: time.Second}
	if !namespaceAllowed(zone, record.Namespace, r.RequireNamespacePolicy) {
		intconditions.MarkFalse(record, fmt.Errorf("zone %q does not permit DNS records from namespace %q", zone.Name, record.Namespace))
		return retry, nil
	}
	ready := conditions.Get(zone, cloudflareoperatoriov1.ConditionTypeReady)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.ObservedGeneration != zone.Generation || zone.Status.ID == "" || !zone.DeletionTimestamp.IsZero() {
		intconditions.MarkUnknown(record, "Zone is not ready for its current generation")
		return retry, nil
	}
	desired := record.Spec
	desired.Name = canonicalDNSName(desired.Name)
	if (desired.Type == "A" || desired.Type == dnsTypeAAAA) && desired.IPRef.Name != "" {
		var ip cloudflareoperatoriov1.IP
		if err := r.Get(ctx, client.ObjectKey{Name: desired.IPRef.Name}, &ip); err != nil {
			intconditions.MarkFalse(record, err)
			return retry, client.IgnoreNotFound(err)
		}
		desired.Content = resolvedIPAddress(&ip)
	}
	if err := validateDNSRecord(desired); err != nil {
		intconditions.MarkFalse(record, err)
		return retry, nil
	}
	account, err := accountNameForDNSRecord(ctx, r.Client, record, zone)
	if err != nil {
		if errors.Is(err, errWaitForAccount) {
			intconditions.MarkUnknown(record, "Cloudflare account is not ready")
		} else {
			intconditions.MarkFalse(record, err)
		}
		return retry, nil
	}
	api, err := cloudflareAPIForAccountName(ctx, r.Client, account)
	if err != nil {
		intconditions.MarkFalse(record, err)
		return retry, nil
	}
	target := cloudflareoperatoriov1.DNSBinding{ZoneID: zone.Status.ID, AccountName: account}
	result, err := r.syncBinding(ctx, record, api, target, desired)
	if err != nil {
		intconditions.MarkFalse(record, err)
		return ctrl.Result{}, err
	}
	if !result {
		return next, nil
	}
	intconditions.MarkTrue(record, "DNS record synced")
	return ctrl.Result{RequeueAfter: positiveInterval(record.Spec.Interval.Duration)}, nil
}

func validateDNSRecord(s cloudflareoperatoriov1.DNSRecordSpec) error {
	if s.Name == "" || s.Type == "" {
		return errors.New("DNS name and type are required")
	}
	if s.TTL != 0 && s.TTL != 1 && (s.TTL < 30 || s.TTL > 86400) {
		return errors.New("TTL must be 1 or between 30 and 86400")
	}
	if recordProxied(s) && normalizedTTL(s.TTL) != 1 {
		return errors.New("TTL must be 1 when proxied")
	}
	if strings.HasPrefix(s.Comment, creationCommentPrefix) {
		return errors.New("comment uses a reserved operator prefix")
	}
	switch s.Type {
	case "A", dnsTypeAAAA:
		addr, err := netip.ParseAddr(s.Content)
		if err != nil || (s.Type == "A") != addr.Is4() || addr.Zone() != "" {
			return fmt.Errorf("content must be a valid %s address", s.Type)
		}
	default:
		if s.Content == "" && s.Data == nil {
			return errors.New("record content or data is required")
		}
	}
	_, err := newCloudflareDNSRecordBody(s)
	return err
}

func (r *DNSRecordReconciler) syncBinding(ctx context.Context, record *cloudflareoperatoriov1.DNSRecord, api *cloudflareClient, target cloudflareoperatoriov1.DNSBinding, desired cloudflareoperatoriov1.DNSRecordSpec) (bool, error) {
	status := &record.Status
	if status.Previous != nil && status.ZoneID != target.ZoneID {
		// A second move was requested mid-flight. Retain the original until the newest destination is ready.
		if status.RecordID != "" {
			interim := cloudflareoperatoriov1.DNSBinding{RecordID: status.RecordID, AccountName: status.AccountName, ZoneID: status.ZoneID}
			if err := r.deleteBinding(ctx, record, interim); err != nil {
				return false, err
			}
		}
		status.RecordID, status.ZoneID, status.AccountName = status.Previous.RecordID, status.Previous.ZoneID, status.Previous.AccountName
		status.Previous = nil
		return false, nil
	}
	if status.Pending != nil && *status.Pending != target {
		if err := r.cancelPending(ctx, record); err != nil {
			return false, err
		}
		return false, nil
	}
	if status.RecordID != "" && (status.ZoneID == target.ZoneID || status.ZoneID == "") {
		duplicate, err := r.otherClaim(ctx, record, status.RecordID)
		if err != nil {
			return false, err
		}
		if duplicate {
			return false, errors.New("remote record is also claimed by another DNSRecord")
		}
		existing, err := getCloudflareDNSRecord(ctx, api, target.ZoneID, status.RecordID)
		if isCloudflareDNSRecordNotFound(err) {
			if status.ZoneID == "" {
				return false, fmt.Errorf("cannot verify legacy record %q in zone %q; restore its original Zone or identify its original status.zoneID and status.accountName", status.RecordID, target.ZoneID)
			}
			// A different credential can hide an existing record. Keep the old binding.
			if status.ZoneID == target.ZoneID && status.AccountName != "" && status.AccountName != target.AccountName {
				return false, err
			}
			status.RecordID = ""
			intconditions.MarkUnknown(record, "Remote record is missing; recreating")
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !r.compareDNSRecord(desired, existing) {
			if err := editCloudflareDNSRecord(ctx, api, target.ZoneID, status.RecordID, desired); err != nil {
				return false, err
			}
		}
		status.ZoneID, status.AccountName = target.ZoneID, target.AccountName
		if status.Previous != nil {
			if err := r.deleteBinding(ctx, record, *status.Previous); err != nil {
				return false, err
			}
			status.Previous = nil
		}
		return true, nil
	}
	return r.establishBinding(ctx, record, api, target, desired)
}

// Write the destination first, then recover or create the provider record, then publish its binding.
// Each transition is committed to the status subresource before the next reconciliation.
func (r *DNSRecordReconciler) establishBinding(ctx context.Context, record *cloudflareoperatoriov1.DNSRecord, api *cloudflareClient, target cloudflareoperatoriov1.DNSBinding, desired cloudflareoperatoriov1.DNSRecordSpec) (bool, error) {
	status := &record.Status
	if status.Pending == nil {
		status.Pending = &target
		intconditions.MarkUnknown(record, "Preparing DNS record binding")
		return false, nil
	}
	// A previous POST may have succeeded even when its response or status update was lost.
	existing, err := findPending(ctx, api, target.ZoneID, record)
	if err != nil {
		return false, err
	}
	if existing.ID == "" {
		params := dns.RecordListParams{Type: cf.F(dns.RecordListParamsType(desired.Type)), Name: cf.F(dns.RecordListParamsName{Exact: cf.F(desired.Name)})}
		records, err := listCloudflareDNSRecords(ctx, api, target.ZoneID, params)
		if err != nil {
			return false, err
		}
		claimed, err := r.claimedRecordIDs(ctx, record)
		if err != nil {
			return false, err
		}
		existing, err = findExistingRecordForAdoption(desired, records, claimed)
		if err != nil {
			return false, err
		}
		if existing.ID == "" {
			desired.Comment = creationCommentPrefix + string(record.UID)
			existing, err = createCloudflareDNSRecord(ctx, api, target.ZoneID, desired)
		} else if !r.compareDNSRecord(desired, existing) {
			// The provider must accept the desired configuration before this object can claim an existing record.
			err = editCloudflareDNSRecord(ctx, api, target.ZoneID, existing.ID, desired)
		}
		if err != nil {
			return false, err
		}
	}
	if existing.ID == "" {
		return false, errors.New("provider returned an empty record ID")
	}
	if status.RecordID != "" {
		status.Previous = &cloudflareoperatoriov1.DNSBinding{ZoneID: status.ZoneID, AccountName: status.AccountName, RecordID: status.RecordID}
	}
	status.RecordID, status.ZoneID, status.AccountName = existing.ID, target.ZoneID, target.AccountName
	status.Pending = nil
	return false, nil
}

func findPending(ctx context.Context, api *cloudflareClient, zoneID string, record *cloudflareoperatoriov1.DNSRecord) (dns.RecordResponse, error) {
	comment := creationCommentPrefix + string(record.UID)
	params := dns.RecordListParams{Comment: cf.F(dns.RecordListParamsComment{Exact: cf.F(comment)})}
	records, err := listCloudflareDNSRecords(ctx, api, zoneID, params)
	if err != nil {
		return dns.RecordResponse{}, err
	}
	var found dns.RecordResponse
	for _, rec := range records {
		if rec.Comment != comment {
			continue
		}
		if found.ID != "" {
			return dns.RecordResponse{}, errors.New("multiple remote records carry the same pending object UID")
		}
		found = rec
	}
	return found, nil
}

func (r *DNSRecordReconciler) cancelPending(ctx context.Context, record *cloudflareoperatoriov1.DNSRecord) error {
	b := record.Status.Pending
	api, err := cloudflareAPIForAccountName(ctx, r.Client, b.AccountName)
	if err != nil {
		return err
	}
	existing, err := findPending(ctx, api, b.ZoneID, record)
	if err != nil {
		return err
	}
	if existing.ID != "" {
		err = deleteCloudflareDNSRecord(ctx, api, b.ZoneID, existing.ID)
		if err != nil && !isCloudflareDNSRecordNotFound(err) {
			return err
		}
	}
	record.Status.Pending = nil
	return nil
}

// compareDNSRecord compares the DNS record to the DNSRecord object
func (r *DNSRecordReconciler) compareDNSRecord(dnsRecordSpec cloudflareoperatoriov1.DNSRecordSpec, existingRecord dns.RecordResponse) bool {
	if canonicalDNSName(dnsRecordSpec.Name) != canonicalDNSName(existingRecord.Name) {
		return false
	}
	if dnsRecordSpec.Type != string(existingRecord.Type) {
		return false
	}
	if !sameRecordContent(dnsRecordSpec, existingRecord) {
		return false
	}
	if normalizedTTL(dnsRecordSpec.TTL) != float64(existingRecord.TTL) {
		return false
	}
	if recordProxied(dnsRecordSpec) != existingRecord.Proxied {
		return false
	}
	if !comparePriority(dnsRecordSpec.Type, dnsRecordSpec.Priority, existingRecord.Priority) {
		return false
	}
	if !compareData(existingRecord.Data, dnsRecordSpec.Data) {
		return false
	}
	if dnsRecordSpec.Comment != existingRecord.Comment {
		return false
	}

	return true
}

// comparePriority compares the priority nil safe
func comparePriority(recordType string, a *uint16, b float64) bool {
	// Cloudflare ignores top-level priority outside MX and URI; SRV uses data.priority.
	if recordType != "MX" && recordType != dnsRecordTypeURI {
		return true
	}
	if a == nil {
		return b == 0
	}

	return float64(*a) == b
}

// compareData compares the data nil safe
func compareData(a any, b *apiextensionsv1.JSON) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	var bb any
	if err := json.Unmarshal(b.Raw, &bb); err != nil {
		return false
	}

	var aa any
	aBytes, err := json.Marshal(a)
	if err != nil {
		return false
	}
	if err := json.Unmarshal(aBytes, &aa); err != nil {
		return false
	}

	return reflect.DeepEqual(aa, bb)
}

func recordProxied(s cloudflareoperatoriov1.DNSRecordSpec) bool {
	// Older CRDs defaulted proxied to true for every type, including DNS-only records.
	return (s.Type == "A" || s.Type == dnsTypeAAAA || s.Type == "CNAME") && (s.Proxied == nil || *s.Proxied)
}

func sameRecordContent(s cloudflareoperatoriov1.DNSRecordSpec, remote dns.RecordResponse) bool {
	if s.Data != nil && s.Content == "" {
		return compareData(remote.Data, s.Data)
	}
	switch s.Type {
	case "A", dnsTypeAAAA:
		a, e := netip.ParseAddr(s.Content)
		b, f := netip.ParseAddr(remote.Content)
		if e == nil && f == nil {
			return a == b
		}
	case "CNAME", "MX", "NS", "PTR":
		return canonicalDNSName(s.Content) == canonicalDNSName(remote.Content)
	case "TXT":
		return normalizedTXT(s.Content) == normalizedTXT(remote.Content)
	}
	return s.Content == remote.Content
}

func normalizedTXT(value string) string {
	if value == "" || value[0] != '"' {
		return value
	}
	var result strings.Builder
	for rest := value; rest != ""; {
		segment, err := strconv.QuotedPrefix(rest)
		if err != nil {
			return value
		}
		decoded, err := strconv.Unquote(segment)
		if err != nil {
			return value
		}
		result.WriteString(decoded)
		rest = strings.TrimSpace(rest[len(segment):])
	}
	return result.String()
}

func findExistingRecordForAdoption(desired cloudflareoperatoriov1.DNSRecordSpec, records []dns.RecordResponse, claimed map[string]struct{}) (dns.RecordResponse, error) {
	var match dns.RecordResponse
	for _, record := range records {
		if _, owned := claimed[record.ID]; owned {
			continue
		}
		if canonicalDNSName(desired.Name) != canonicalDNSName(record.Name) || desired.Type != string(record.Type) {
			continue
		}
		if strings.HasPrefix(record.Comment, creationCommentPrefix) || !sameRecordContent(desired, record) {
			continue
		}
		if !comparePriority(desired.Type, desired.Priority, record.Priority) {
			continue
		}
		if match.ID != "" {
			return dns.RecordResponse{}, fmt.Errorf("multiple Cloudflare records matched %s %s; resolve duplicate records before adoption", desired.Type, desired.Name)
		}
		match = record
	}
	return match, nil
}

func canonicalDNSName(name string) string {
	return strings.ToLower(strings.TrimSuffix(name, "."))
}

func resolvedIPAddress(ip *cloudflareoperatoriov1.IP) string {
	if ip.Status.Address != "" {
		return ip.Status.Address
	}
	return ip.Spec.Address
}

// Select the most specific zone first. Account selection cannot fall through to a parent domain.
func selectZone(record *cloudflareoperatoriov1.DNSRecord, zones []cloudflareoperatoriov1.Zone) (*cloudflareoperatoriov1.Zone, error) {
	name := canonicalDNSName(record.Spec.Name)
	longest := 0
	var selected *cloudflareoperatoriov1.Zone
	count := 0
	for i := range zones {
		z := &zones[i]
		domain := canonicalDNSName(z.Spec.Name)
		if domain == "" || len(domain) < longest || (name != domain && !strings.HasSuffix(name, "."+domain)) {
			continue
		}
		if len(domain) > longest {
			longest = len(domain)
			selected = nil
			count = 0
		}
		if account := record.Spec.AccountRef.Name; account != "" && z.Spec.AccountRef.Name != "" && account != z.Spec.AccountRef.Name {
			continue
		}
		selected = z
		count++
	}
	if count == 0 {
		return nil, fmt.Errorf("no matching zone for %q and Account %q", name, record.Spec.AccountRef.Name)
	}
	if count > 1 {
		return nil, fmt.Errorf("multiple Zones match %q; specify a unique Account or remove the duplicate Zone", name)
	}
	return selected, nil
}

// requestsForIPChange returns a list of reconcile.Requests for DNSRecords that need to be reconciled if the IP changes
func (r *DNSRecordReconciler) requestsForIPChange(ctx context.Context, o client.Object) []reconcile.Request {
	ip, ok := o.(*cloudflareoperatoriov1.IP)
	if !ok {
		err := fmt.Errorf("expected an IP, got %T", o)
		ctrl.LoggerFrom(ctx).Error(err, "failed to get requests for IP change")
		return nil
	}

	var dnsRecords cloudflareoperatoriov1.DNSRecordList
	if err := r.List(ctx, &dnsRecords, client.MatchingFields{
		cloudflareoperatoriov1.IPRefIndexKey: client.ObjectKeyFromObject(ip).Name,
	}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list DNSRecords for IP change")
		return nil
	}

	reqs := make([]reconcile.Request, 0, len(dnsRecords.Items))
	for i := range dnsRecords.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&dnsRecords.Items[i])})
	}
	return reqs
}

func (r *DNSRecordReconciler) requestsForAccountChange(ctx context.Context, o client.Object) []reconcile.Request {
	account, ok := o.(*cloudflareoperatoriov1.Account)
	if !ok {
		err := fmt.Errorf("expected an Account, got %T", o)
		ctrl.LoggerFrom(ctx).Error(err, "failed to get requests for account change")
		return nil
	}

	return r.requestsForAccountNames(ctx, map[string]struct{}{account.Name: {}})
}

func (r *DNSRecordReconciler) requestsForAccountSecretChange(ctx context.Context, o client.Object) []reconcile.Request {
	secret := client.ObjectKeyFromObject(o)

	var accounts cloudflareoperatoriov1.AccountList
	if err := r.List(ctx, &accounts, client.MatchingFields{accountSecretIndex: secret.String()}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list Accounts for account secret change")
		return nil
	}

	accountNames := make(map[string]struct{})
	for i := range accounts.Items {
		accountNames[accounts.Items[i].Name] = struct{}{}
	}

	return r.requestsForAccountNames(ctx, accountNames)
}

func (r *DNSRecordReconciler) requestsForAccountNames(ctx context.Context, accountNames map[string]struct{}) []reconcile.Request {
	if len(accountNames) == 0 {
		return nil
	}

	var (
		dnsRecords cloudflareoperatoriov1.DNSRecordList
		zones      cloudflareoperatoriov1.ZoneList
		accounts   cloudflareoperatoriov1.AccountList
	)

	if err := r.List(ctx, &dnsRecords); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list DNSRecords for account change")
		return nil
	}
	if err := r.List(ctx, &zones); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list Zones for account change")
		return nil
	}
	if err := r.List(ctx, &accounts); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list Accounts for account change fallback")
		return nil
	}

	singleAccountFallback := len(accounts.Items) == 1
	singleAccountName := ""
	if singleAccountFallback {
		singleAccountName = accounts.Items[0].Name
	}

	reqs := make([]reconcile.Request, 0, len(dnsRecords.Items))
	for i := range dnsRecords.Items {
		dnsRecord := &dnsRecords.Items[i]
		accountName := dnsRecord.Spec.AccountRef.Name
		if accountName == "" {
			if zone, err := selectZone(dnsRecord, zones.Items); err == nil {
				accountName = zone.Spec.AccountRef.Name
			}
		}
		if accountName == "" && singleAccountFallback {
			accountName = singleAccountName
		}
		if _, found := accountNames[accountName]; found {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(dnsRecord)})
		}
	}

	return reqs
}

func (r *DNSRecordReconciler) finalize(ctx context.Context, zone *cloudflareoperatoriov1.Zone, record *cloudflareoperatoriov1.DNSRecord) (ctrl.Result, error) {
	if record.Status.Pending != nil {
		return ctrl.Result{RequeueAfter: time.Second}, r.cancelPending(ctx, record)
	}
	if record.Status.RecordID != "" && record.Status.ZoneID == "" {
		if zone == nil || zone.Status.ID == "" {
			return ctrl.Result{}, errors.New("restore the original Zone before finalizing a legacy DNSRecord")
		}
		account, err := accountNameForDNSRecord(ctx, r.Client, record, zone)
		if err != nil {
			return ctrl.Result{}, err
		}
		api, err := cloudflareAPIForAccountName(ctx, r.Client, account)
		if err != nil {
			return ctrl.Result{}, err
		}
		if _, err = getCloudflareDNSRecord(ctx, api, zone.Status.ID, record.Status.RecordID); err != nil {
			return ctrl.Result{}, fmt.Errorf("cannot verify legacy record identity: %w", err)
		}
		record.Status.ZoneID, record.Status.AccountName = zone.Status.ID, account
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if record.Status.Previous != nil {
		if err := r.deleteBinding(ctx, record, *record.Status.Previous); err != nil {
			return ctrl.Result{}, err
		}
	}
	if record.Status.RecordID != "" {
		if err := r.deleteBinding(ctx, record, cloudflareoperatoriov1.DNSBinding{ZoneID: record.Status.ZoneID, AccountName: record.Status.AccountName, RecordID: record.Status.RecordID}); err != nil {
			return ctrl.Result{}, err
		}
	}
	_, err := setFinalizer(ctx, r.Client, record, false)
	return ctrl.Result{}, err
}

func (r *DNSRecordReconciler) deleteBinding(ctx context.Context, record *cloudflareoperatoriov1.DNSRecord, b cloudflareoperatoriov1.DNSBinding) error {
	claimed, err := r.claimedRecordIDs(ctx, record)
	if err != nil {
		return err
	}
	if _, found := claimed[b.RecordID]; found {
		return nil
	}
	if b.ZoneID == "" || b.AccountName == "" {
		return errors.New("remote zone and account identity are required for deletion")
	}
	api, err := cloudflareAPIForAccountName(ctx, r.Client, b.AccountName)
	if err != nil {
		return err
	}
	err = deleteCloudflareDNSRecord(ctx, api, b.ZoneID, b.RecordID)
	if isCloudflareDNSRecordNotFound(err) {
		return nil
	}
	return err
}

func (r *DNSRecordReconciler) claimedRecordIDs(ctx context.Context, record *cloudflareoperatoriov1.DNSRecord) (map[string]struct{}, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var records cloudflareoperatoriov1.DNSRecordList
	if err := reader.List(ctx, &records); err != nil {
		return nil, err
	}
	claimed := make(map[string]struct{})
	for _, other := range records.Items {
		if client.ObjectKeyFromObject(&other) != client.ObjectKeyFromObject(record) {
			if old := other.Status.Previous; old != nil {
				claimed[old.RecordID] = struct{}{}
			}
			if other.Status.RecordID != "" {
				claimed[other.Status.RecordID] = struct{}{}
			}
		}
	}
	return claimed, nil
}

const recordIDIndex = ".status.remoteRecordIDs"
const zoneSuffixIndex = ".spec.zoneSuffixes"

func boundIDs(obj client.Object) []string {
	s := obj.(*cloudflareoperatoriov1.DNSRecord).Status
	var ids []string
	if s.RecordID != "" {
		ids = append(ids, s.RecordID)
	}
	if s.Previous != nil {
		ids = append(ids, s.Previous.RecordID)
	}
	return ids
}

func zoneSuffixes(obj client.Object) []string {
	name := canonicalDNSName(obj.(*cloudflareoperatoriov1.DNSRecord).Spec.Name)
	var keys []string
	for name != "" {
		keys = append(keys, name)
		_, name, _ = strings.Cut(name, ".")
	}
	return keys
}

func (r *DNSRecordReconciler) requestsForZoneChange(ctx context.Context, o client.Object) []reconcile.Request {
	name := canonicalDNSName(o.(*cloudflareoperatoriov1.Zone).Spec.Name)
	var records cloudflareoperatoriov1.DNSRecordList
	if err := r.List(ctx, &records, client.MatchingFields{zoneSuffixIndex: name}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to list DNSRecords for Zone change")
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(records.Items))
	for i := range records.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&records.Items[i])})
	}
	return reqs
}

func (r *DNSRecordReconciler) otherClaim(ctx context.Context, record *cloudflareoperatoriov1.DNSRecord, id string) (bool, error) {
	var records cloudflareoperatoriov1.DNSRecordList
	if err := r.List(ctx, &records, client.MatchingFields{recordIDIndex: id}); err != nil {
		return false, err
	}
	for _, other := range records.Items {
		if client.ObjectKeyFromObject(record) != client.ObjectKeyFromObject(&other) {
			claimed, err := r.claimedRecordIDs(ctx, record)
			_, found := claimed[id]
			return found, err
		}
	}
	return false, nil
}
