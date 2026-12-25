//nolint:testpackage // Exercise the monitoring render and RBAC actions together.
package monitoring

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	dsciv2 "github.com/opendatahub-io/opendatahub-operator/v2/api/dscinitialization/v2"
	serviceApi "github.com/opendatahub-io/opendatahub-operator/v2/api/services/v1alpha1"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster/gvk"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/actions/render/template"
	odhtypes "github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/resources"
)

func TestServiceMonitorTokenFileRBAC(t *testing.T) {
	const namespace = "custom-monitoring"
	reviewErr := errors.New("cannot create SelfSubjectReview")
	for _, tc := range []struct {
		name      string
		username  string
		reviewErr error
		wantGrant bool
	}{
		{name: "operator", username: "system:serviceaccount:custom-operators:platform-manager", wantGrant: true},
		{name: "external user", username: "test-user"},
		{name: "failed identity lookup", reviewErr: reviewErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, dsciv2.AddToScheme(scheme))
			dsci := &dsciv2.DSCInitialization{ObjectMeta: metav1.ObjectMeta{Name: "default-dsci"}}
			dsci.Spec.ApplicationsNamespace = "custom-applications"
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dsci).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					review, ok := obj.(*authenticationv1.SelfSubjectReview)
					require.True(t, ok)
					review.Status.UserInfo.Username = tc.username
					return tc.reviewErr
				},
			}).Build()
			monitoring := &serviceApi.Monitoring{}
			monitoring.Spec.Namespace = namespace
			rr := &odhtypes.ReconciliationRequest{
				Instance: monitoring,
				Client:   cli,
				Templates: []odhtypes.TemplateInfo{
					{FS: resourcesFS, Path: PrometheusSelfServiceMonitorTemplate},
					{FS: resourcesFS, Path: CollectorServiceMonitorsTemplate},
				},
			}
			render := template.NewAction(template.WithData(map[string]any{
				"Namespace":         namespace,
				"OperatorNamespace": "custom-operators",
				"Metrics":           true,
			}))
			require.NoError(t, render(t.Context(), rr))
			require.Len(t, rr.Resources, 4)

			err := addServiceMonitorTokenFileRBAC(t.Context(), rr)
			if tc.reviewErr != nil {
				require.ErrorIs(t, err, tc.reviewErr)
			} else {
				require.NoError(t, err)
			}
			if !tc.wantGrant {
				require.Len(t, rr.Resources, 4)
				return
			}

			ordered, err := resources.SortByApplyOrder(t.Context(), rr.Resources)
			require.NoError(t, err)
			require.Len(t, ordered, 6)
			require.Equal(t, gvk.Role, ordered[0].GroupVersionKind())
			require.Equal(t, gvk.RoleBinding, ordered[1].GroupVersionKind())
			require.Equal(t, gvk.ServiceMonitor, ordered[2].GroupVersionKind())

			var role rbacv1.Role
			var binding rbacv1.RoleBinding
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(ordered[0].Object, &role))
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(ordered[1].Object, &binding))
			require.Equal(t, namespace, role.Namespace)
			require.Equal(t, namespace, binding.Namespace)
			require.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name}, binding.RoleRef)
			require.Equal(t, []rbacv1.Subject{
				{Kind: rbacv1.ServiceAccountKind, Namespace: "custom-operators", Name: "platform-manager"},
			}, binding.Subjects)
			require.Equal(t, []rbacv1.PolicyRule{
				{
					APIGroups: []string{"authorization.observability.openshift.io"},
					Resources: []string{"servicemonitors/bearertokenfile"},
					Verbs:     []string{"create"},
				},
				{
					APIGroups: []string{"authorization.observability.openshift.io"},
					Resources: []string{"servicemonitors/bearertokenfile"},
					Verbs:     []string{"update"},
					ResourceNames: []string{
						"data-science-collector-monitor",
						"data-science-prometheus-monitor",
						"opendatahub-operator-metrics",
						"prometheus-self-fixed",
					},
				},
			}, role.Rules)
		})
	}
}
