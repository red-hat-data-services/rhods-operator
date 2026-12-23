package aipipelines

import (
	"context"
	"errors"
	"fmt"

	rbacv1 "k8s.io/api/rbac/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configApi "github.com/opendatahub-io/opendatahub-operator/v2/api/config/v1alpha2"
	"github.com/opendatahub-io/opendatahub-operator/v2/internal/controller/modules"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster/gvk"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"
)

const serviceMonitorRoleName = "data-science-pipelines-operator-coo-monitor-writer"

// CustomizeOperatorResources grants COO scopes to the DSPO service account
// only in the monitoring namespace. The deploy action applies RBAC first.
func (h *handler) CustomizeOperatorResources(ctx context.Context, rr *types.ReconciliationRequest) error {
	injection := types.GetModuleEnvInjection(rr)
	if injection == nil || injection.MonitoringNamespace == "" {
		return nil
	}

	for i := range rr.Resources {
		deployment := &rr.Resources[i]
		if deployment.GroupVersionKind() != gvk.Deployment || deployment.GetName() != h.GetDeploymentName() ||
			deployment.GetNamespace() != injection.ApplicationsNamespace {
			continue
		}
		exists, err := cluster.NamespaceExists(ctx, rr.Client, injection.MonitoringNamespace)
		if err != nil {
			return fmt.Errorf("checking monitoring namespace for AI Pipelines COO RBAC: %w", err)
		}
		if !exists {
			return nil
		}

		account, _, err := unstructured.NestedString(deployment.Object, "spec", "template", "spec", "serviceAccountName")
		if err != nil {
			return fmt.Errorf("reading AI Pipelines operator service account: %w", err)
		}
		if account == "" || deployment.GetNamespace() == "" {
			return errors.New("AI Pipelines operator deployment must specify its service account and namespace")
		}

		return addServiceMonitorRBAC(rr, injection.MonitoringNamespace, deployment.GetNamespace(), account)
	}
	return nil
}

func addServiceMonitorRBAC(rr *types.ReconciliationRequest, monitoringNamespace, applicationsNamespace, account string) error {
	const (
		group          = "authorization.observability.openshift.io"
		monitorName    = "data-science-pipelines-operator-rhoai-service-monitor"
		crossNamespace = "servicemonitors/crossnamespace"
	)
	scopes := []string{crossNamespace, "servicemonitors/bearertokenfile"}
	metadata := metav1.ObjectMeta{Name: serviceMonitorRoleName, Namespace: monitoringNamespace}
	role := &rbacv1.Role{
		ObjectMeta: metadata,
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{group}, Resources: scopes, Verbs: []string{"create"}},
			{APIGroups: []string{group}, Resources: scopes, ResourceNames: []string{monitorName}, Verbs: []string{"update"}},
			{APIGroups: []string{group}, Resources: []string{crossNamespace}, ResourceNames: []string{monitorName}, Verbs: []string{"delete"}},
		},
	}
	role.SetGroupVersionKind(gvk.Role)
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metadata,
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: account, Namespace: applicationsNamespace}},
	}
	binding.SetGroupVersionKind(gvk.RoleBinding)
	return rr.AddResources(role, binding)
}

// DeleteOperatorResources also removes the post-render grant after the module
// CR is gone, even if no other module manifests are rendered for garbage collection.
func (h *handler) DeleteOperatorResources(ctx context.Context, cli client.Client, platform *modules.PlatformContext) error {
	if err := h.BaseHandler.DeleteOperatorResources(ctx, cli, platform); err != nil {
		return err
	}
	if platform == nil || platform.MonitoringNamespace == "" {
		return nil
	}

	key := client.ObjectKey{Namespace: platform.MonitoringNamespace, Name: serviceMonitorRoleName}
	for _, obj := range []client.Object{&rbacv1.RoleBinding{}, &rbacv1.Role{}} {
		if err := cli.Get(ctx, key, obj); err != nil {
			if k8serr.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("getting AI Pipelines COO RBAC %T %s: %w", obj, key, err)
		}

		owner := metav1.GetControllerOf(obj)
		if owner == nil || owner.Kind != gvk.Platform.Kind || owner.APIVersion != gvk.Platform.GroupVersion().String() ||
			owner.Name != configApi.PlatformInstanceName {
			continue
		}

		uid := obj.GetUID()
		if err := cli.Delete(ctx, obj, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting AI Pipelines COO RBAC %T %s: %w", obj, key, err)
		}
	}
	return nil
}
