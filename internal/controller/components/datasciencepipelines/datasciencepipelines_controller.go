/*
Copyright 2023.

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

package datasciencepipelines

import (
	"context"
	"errors"
	"time"

	securityv1 "github.com/openshift/api/security/v1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	componentApi "github.com/opendatahub-io/opendatahub-operator/v2/api/components/v1alpha1"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/actions"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/actions/deploy"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/actions/gc"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/actions/render/kustomize"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/actions/status/deployments"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/actions/status/releases"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/handlers"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/predicates/component"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/predicates/resources"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/reconciler"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/metadata/labels"
)

func (s *componentHandler) NewComponentReconciler(ctx context.Context, mgr ctrl.Manager) error {
	builder := reconciler.ReconcilerFor(mgr, &componentApi.DataSciencePipelines{}).
		// customized Owns() for Component with new predicates
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Secret{}).
		Owns(&rbacv1.ClusterRoleBinding{}).
		Owns(&rbacv1.ClusterRole{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&corev1.Service{}).
		Owns(&monitoringv1.ServiceMonitor{}).
		Owns(&appsv1.Deployment{}, reconciler.WithPredicates(resources.NewDeploymentPredicate())).
		Owns(&securityv1.SecurityContextConstraints{}).
		WithAction(checkPreConditions).
		WithAction(initialize).
		WithAction(devFlags).
		WithAction(argoWorkflowsControllersOptions).
		WithAction(releases.NewAction()).
		WithAction(kustomize.NewAction(
			kustomize.WithLabel(labels.ODH.Component(LegacyComponentName), labels.True),
			kustomize.WithLabel(labels.K8SCommon.PartOf, LegacyComponentName),
		)).
		WithAction(addDSPANamespaceRole).
		WithAction(deploy.NewAction(deploy.WithCache())).
		WithAction(deployments.NewAction()).
		// Collect rendered resources before reconciling project grants.
		WithAction(gc.NewAction(gc.WithObjectPredicate(dspaGrantGC))).
		// declares the list of additional, controller specific conditions that are
		// contributing to the controller readiness status
		WithConditions(conditionTypes...)

	return buildDSPAWatchReconciler(ctx, mgr, builder)
}

func buildDSPAWatchReconciler(
	ctx context.Context,
	mgr ctrl.Manager,
	builder *reconciler.ReconcilerBuilder[*componentApi.DataSciencePipelines],
) error {
	controller, err := builder.
		Watches(
			&extv1.CustomResourceDefinition{},
			reconciler.WithEventHandler(
				handlers.ToNamed(componentApi.DataSciencePipelinesInstanceName)),
			reconciler.WithPredicates(
				component.ForLabel(labels.ODH.Component(LegacyComponentName), labels.True)),
		).
		WatchesGVK(dspaGVK,
			reconciler.WithEventHandler(handlers.ToNamed(componentApi.DataSciencePipelinesInstanceName)),
			reconciler.WithPredicates(predicate.Funcs{UpdateFunc: func(event.UpdateEvent) bool { return false }}),
			reconciler.Dynamic(reconciler.CrdExists(dspaGVK))).
		Build(ctx)
	if err != nil {
		return err
	}

	// Build appends dynamic watch registration after its configured actions.
	// Register watches before reconciling grants, which can fail per project.
	controller.AddAction(reconcileDSPAPermissions(mgr.GetAPIReader()))
	// Project bindings outside the manager cache cannot enqueue a reconcile.
	controller.RequeueAfter = 30 * time.Second

	return nil
}

func reconcileDSPAPermissions(reader client.Reader) actions.Fn {
	reconcileGrants := configureDSPANamespaceGrants(reader)
	reconcileAuthDelegation := configureDSPAAuthDelegation(reader)
	return func(ctx context.Context, rr *types.ReconciliationRequest) error {
		// The per-project grants and auth-delegation bindings replace RBAC
		// that a legacy DSPO manages on its own. Only take ownership when the
		// rendered DSPO runs in platform-managed mode; otherwise two operators
		// would write the same bindings with disjoint ownership assumptions.
		scoped, err := scopedDSPAManifests(rr)
		if err != nil || !scoped {
			return err
		}
		grantErr := errors.Join(reconcileGrants(ctx, rr), reconcileAuthDelegation(ctx, rr))
		return errors.Join(grantErr, completeScopedDSPORollout(ctx, rr, reader, grantErr == nil))
	}
}
