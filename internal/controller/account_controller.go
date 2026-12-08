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
	"time"

	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cloudflareoperatoriov1 "github.com/containeroo/cloudflare-operator/api/v1"
	intconditions "github.com/containeroo/cloudflare-operator/internal/conditions"
	"github.com/containeroo/cloudflare-operator/internal/metrics"
	intpredicates "github.com/containeroo/cloudflare-operator/internal/predicates"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// AccountReconciler reconciles an Account object
type AccountReconciler struct {
	client.Client

	RetryInterval time.Duration
}

const accountSecretIndex = ".spec.apiToken.secretRef"

var errWaitForAccount = errors.New("must wait for account")

// SetupWithManager sets up the controller with the Manager.
func (r *AccountReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &cloudflareoperatoriov1.Account{}, accountSecretIndex, func(o client.Object) []string {
		ref := o.(*cloudflareoperatoriov1.Account).Spec.ApiToken.SecretRef
		return []string{client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}.String()}
	}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&cloudflareoperatoriov1.Account{}, builder.WithPredicates(intpredicates.ResourceChanged{})).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.requestsForSecretChange)).
		Complete(r)
}

// +kubebuilder:rbac:groups=cloudflare-operator.io,resources=accounts,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=cloudflare-operator.io,resources=accounts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cloudflare-operator.io,resources=accounts/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *AccountReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	account := &cloudflareoperatoriov1.Account{}
	if err := r.Get(ctx, req.NamespacedName, account); err != nil {
		if apierrors.IsNotFound(err) {
			metrics.AccountFailureCounter.DeleteLabelValues(req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Older releases added a finalizer for in-process metrics.
	if changed, err := setFinalizer(ctx, r.Client, account, false); changed || err != nil {
		return ctrl.Result{RequeueAfter: time.Second}, err
	}
	if !account.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	defer persistStatus(ctx, r.Client, account.DeepCopy(), account, &retErr)

	return r.reconcileAccount(ctx, account)
}

// reconcileAccount reconciles the account
func (r *AccountReconciler) reconcileAccount(ctx context.Context, account *cloudflareoperatoriov1.Account) (ctrl.Result, error) {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{
		Namespace: account.Spec.ApiToken.SecretRef.Namespace,
		Name:      account.Spec.ApiToken.SecretRef.Name,
	}, secret); err != nil {
		intconditions.MarkFalse(account, err)
		if apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: r.RetryInterval}, nil
		}
		return ctrl.Result{}, err
	}

	cloudflareAPIToken := string(secret.Data["apiToken"])
	if cloudflareAPIToken == "" {
		intconditions.MarkFalse(account, errors.New("secret has no key named \"apiToken\""))
		return ctrl.Result{RequeueAfter: r.RetryInterval}, nil
	}

	intconditions.MarkTrue(account, "Account is ready")

	return ctrl.Result{RequeueAfter: positiveInterval(account.Spec.Interval.Duration)}, nil
}

func (r *AccountReconciler) requestsForSecretChange(ctx context.Context, o client.Object) []reconcile.Request {
	secret := client.ObjectKeyFromObject(o)

	var accounts cloudflareoperatoriov1.AccountList
	if err := r.List(ctx, &accounts, client.MatchingFields{accountSecretIndex: secret.String()}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list Accounts for secret change")
		return nil
	}

	reqs := make([]reconcile.Request, 0, len(accounts.Items))
	for i := range accounts.Items {

		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&accounts.Items[i])})
	}

	return reqs
}
