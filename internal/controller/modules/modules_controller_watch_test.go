//nolint:testpackage // Exercises package-private registry wiring directly.
package modules

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configApi "github.com/opendatahub-io/opendatahub-operator/v2/api/config/v1alpha2"
	dscApi "github.com/opendatahub-io/opendatahub-operator/v2/api/datasciencecluster/v3"
	dsciv2 "github.com/opendatahub-io/opendatahub-operator/v2/api/dscinitialization/v2"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/reconciler"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/utils/test/fakeclient"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/utils/test/scheme"
)

type mockManager struct {
	manager.Manager

	client client.Client
	scheme *runtime.Scheme
}

func TestMonitoringNamespaceRequests(t *testing.T) {
	dsci := &dsciv2.DSCInitialization{ObjectMeta: metav1.ObjectMeta{Name: "default-dsci"}}
	dsci.Spec.Monitoring.Namespace = "custom-monitoring"
	cli, err := fakeclient.New(fakeclient.WithObjects(dsci))
	require.NoError(t, err)
	requests := []reconcile.Request{{NamespacedName: client.ObjectKey{Name: configApi.PlatformInstanceName}}}
	require.Equal(t, requests, monitoringNamespaceRequests(t.Context(), cli, "custom-monitoring", requests))
	require.Empty(t, monitoringNamespaceRequests(t.Context(), cli, "other-namespace", requests))

	withoutDSCI, err := fakeclient.New()
	require.NoError(t, err)
	require.Empty(t, monitoringNamespaceRequests(t.Context(), withoutDSCI, "custom-monitoring", requests))

	failedLookup, err := fakeclient.New(fakeclient.WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("DSCI lookup failed")
		},
	}))
	require.NoError(t, err)
	require.Equal(t, requests, monitoringNamespaceRequests(t.Context(), failedLookup, "custom-monitoring", requests))
}

func (m *mockManager) GetClient() client.Client   { return m.client }
func (m *mockManager) GetScheme() *runtime.Scheme { return m.scheme }

func TestAddDSCCompatibilityProjectorWatchesWatchesNonProjectorModules(t *testing.T) {
	withTestRegistry(t)

	DefaultRegistry().Add(provisioningModuleStub{
		moduleName: testProvisioningModuleName,
		enabled:    true,
		status:     &ModuleStatus{},
	})

	s, err := scheme.New()
	if err != nil {
		t.Fatalf("create scheme: %v", err)
	}
	cli, err := fakeclient.New(fakeclient.WithScheme(s))
	if err != nil {
		t.Fatalf("create fake client: %v", err)
	}
	mgr := &mockManager{client: cli, scheme: s}

	builder := reconciler.ReconcilerFor(mgr, &dscApi.DataScienceCluster{})
	builder = AddDSCCompatibilityProjectorWatches(builder)

	watches := reflect.ValueOf(builder).Elem().FieldByName("watches")
	if got := watches.Len(); got != 1 {
		t.Fatalf("expected DSC builder to watch non-projector module CR status, got %d watches", got)
	}
}
