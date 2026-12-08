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
	"reflect"

	api "github.com/containeroo/cloudflare-operator/api/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func persistStatus(ctx context.Context, kube client.Client, before, after client.Object, reconcileErr *error) {
	if reflect.DeepEqual(before, after) {
		return
	}
	err := kube.Status().Patch(ctx, after, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	*reconcileErr = errors.Join(*reconcileErr, client.IgnoreNotFound(err))
}

func setFinalizer(ctx context.Context, kube client.Client, obj client.Object, want bool) (bool, error) {
	if controllerutil.ContainsFinalizer(obj, api.CloudflareOperatorFinalizer) == want {
		return false, nil
	}
	before := obj.DeepCopyObject().(client.Object)
	if want {
		controllerutil.AddFinalizer(obj, api.CloudflareOperatorFinalizer)
	} else {
		controllerutil.RemoveFinalizer(obj, api.CloudflareOperatorFinalizer)
	}
	return true, client.IgnoreNotFound(kube.Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})))
}
