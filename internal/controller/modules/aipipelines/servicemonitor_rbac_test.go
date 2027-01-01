package aipipelines_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configApi "github.com/opendatahub-io/opendatahub-operator/v2/api/config/v1alpha2"
	"github.com/opendatahub-io/opendatahub-operator/v2/internal/controller/modules"
	"github.com/opendatahub-io/opendatahub-operator/v2/internal/controller/modules/aipipelines"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster/gvk"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/resources"
)

func TestCustomizeOperatorResources(t *testing.T) {
	for _, tc := range []struct {
		name                string
		deployment          string
		deploymentNamespace string
		monitoringNamespace string
		namespaceExists     bool
		wantRBAC            bool
	}{
		{"custom namespaces", aipipelines.ControllerDeploymentName, "custom-apps", "custom-monitoring", true, true},
		{"monitoring not configured", aipipelines.ControllerDeploymentName, "custom-apps", "", false, false},
		{"monitoring namespace missing", aipipelines.ControllerDeploymentName, "custom-apps", "custom-monitoring", false, false},
		{"unrelated deployment", "other-operator", "custom-apps", "custom-monitoring", true, false},
		{"deployment outside applications namespace", aipipelines.ControllerDeploymentName, "other-apps", "custom-monitoring", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deployment := unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata":   map[string]any{"name": tc.deployment, "namespace": tc.deploymentNamespace},
				"spec": map[string]any{"template": map[string]any{
					"spec": map[string]any{"serviceAccountName": "custom-pipelines-operator"},
				}},
			}}
			builder := fake.NewClientBuilder()
			if tc.namespaceExists {
				builder.WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tc.monitoringNamespace}})
			}
			rr := &types.ReconciliationRequest{Client: builder.Build(), Resources: []unstructured.Unstructured{deployment}}
			types.SetModuleEnvInjection(rr, &types.ModuleEnvInjection{
				ApplicationsNamespace: "custom-apps",
				MonitoringNamespace:   tc.monitoringNamespace,
			})

			require.NoError(t, aipipelines.NewHandler().CustomizeOperatorResources(t.Context(), rr))
			if !tc.wantRBAC {
				require.Equal(t, []unstructured.Unstructured{deployment}, rr.Resources)
				return
			}

			ordered, err := resources.SortByApplyOrder(t.Context(), rr.Resources)
			require.NoError(t, err)
			require.Len(t, ordered, 3)
			require.Equal(t, gvk.Role, ordered[0].GroupVersionKind())
			require.Equal(t, gvk.RoleBinding, ordered[1].GroupVersionKind())
			require.Equal(t, deployment, ordered[2])
			var role rbacv1.Role
			var binding rbacv1.RoleBinding
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(ordered[0].Object, &role))
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(ordered[1].Object, &binding))
			require.Equal(t, tc.monitoringNamespace, role.Namespace)
			require.Equal(t, tc.monitoringNamespace, binding.Namespace)
			require.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name}, binding.RoleRef)
			require.Equal(t, []rbacv1.Subject{{Kind: "ServiceAccount", Name: "custom-pipelines-operator", Namespace: "custom-apps"}}, binding.Subjects)
			const group = "authorization.observability.openshift.io"
			const monitor = "data-science-pipelines-operator-rhoai-service-monitor"
			scopes := []string{"servicemonitors/crossnamespace", "servicemonitors/bearertokenfile"}
			require.ElementsMatch(t, []rbacv1.PolicyRule{
				{APIGroups: []string{group}, Resources: scopes, Verbs: []string{"create"}},
				{APIGroups: []string{group}, Resources: scopes, ResourceNames: []string{monitor}, Verbs: []string{"update"}},
				{APIGroups: []string{group}, Resources: []string{"servicemonitors/crossnamespace"}, ResourceNames: []string{monitor}, Verbs: []string{"delete"}},
			}, role.Rules)
		})
	}
}

func TestDeleteOperatorResourcesRemovesOnlyManagedGrant(t *testing.T) {
	const roleName = "data-science-pipelines-operator-coo-monitor-writer"
	platform := &configApi.Platform{ObjectMeta: metav1.ObjectMeta{Name: configApi.PlatformInstanceName, UID: "platform"}}
	platform.SetGroupVersionKind(gvk.Platform)
	for _, owned := range []bool{true, false} {
		key := client.ObjectKey{Namespace: "custom-monitoring", Name: roleName}
		metadata := metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "resource"}
		if owned {
			metadata.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(platform, gvk.Platform)}
		}
		cli := fake.NewClientBuilder().WithObjects(
			&rbacv1.Role{ObjectMeta: metadata},
			&rbacv1.RoleBinding{ObjectMeta: metadata},
		).Build()
		handler := aipipelines.NewHandler()
		// Isolate the post-render grant from the module's static manifests.
		handler.Config.ManifestDir = ""
		for range 2 {
			require.NoError(t, handler.DeleteOperatorResources(t.Context(), cli, &modules.PlatformContext{MonitoringNamespace: key.Namespace}))
		}

		for _, obj := range []client.Object{&rbacv1.Role{}, &rbacv1.RoleBinding{}} {
			err := cli.Get(t.Context(), key, obj)
			if owned {
				require.Error(t, err)
				require.NoError(t, client.IgnoreNotFound(err))
			} else {
				require.NoError(t, err)
			}
		}
	}
}
