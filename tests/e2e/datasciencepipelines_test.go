package e2e_test

import (
	"testing"

	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	componentApi "github.com/opendatahub-io/opendatahub-operator/v2/api/components/v1alpha1"
	aipipelinesModule "github.com/opendatahub-io/opendatahub-operator/v2/internal/controller/modules/aipipelines"
	"github.com/opendatahub-io/opendatahub-operator/v2/internal/controller/status"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster/gvk"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/utils/test/matchers/jq"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/utils/test/testf"

	. "github.com/onsi/gomega"
)

type DataSciencePipelinesTestCtx struct {
	*ComponentTestCtx
}

func aiPipelinesTestSuite(t *testing.T) {
	t.Helper()

	ct, err := NewModuleTestCtx(t, aipipelinesModule.NewHandler())
	require.NoError(t, err)

	componentCtx := DataSciencePipelinesTestCtx{
		ComponentTestCtx: ct,
	}

	// Define test cases.
	testCases := []TestCase{
		{"Validate component enabled", componentCtx.ValidateComponentEnabled},
		{"Validate module enabled", componentCtx.ValidateModuleEnabled},
		{"Validate component conditions", componentCtx.ValidateConditions},
		{"Validate COO ServiceMonitor access", componentCtx.ValidateCOOServiceMonitorAccess},
		{"Validate operands have OwnerReferences", componentCtx.ValidateOperandsOwnerReferences},
		{"Validate update operand resources", componentCtx.ValidateUpdateDeploymentResources},
		{"Validate component releases", componentCtx.ValidateComponentReleases},
		{"Validate platform release", componentCtx.ValidatePlatformRelease},
		{"Validate argoWorkflowsControllers options", componentCtx.ValidateArgoWorkflowsControllersOptions},
		{"Validate resource deletion recovery", componentCtx.ValidateAllDeletionRecovery},
		{"Validate component disabled", componentCtx.ValidateComponentDisabled},
		{"Validate module disabled", componentCtx.ValidateModuleDisabled},
	}

	// Run the test suite.
	RunTestCases(t, testCases)
}

func (tc *DataSciencePipelinesTestCtx) ValidateCOOServiceMonitorAccess(t *testing.T) {
	t.Helper()
	skipUnless(t, Tier2)

	hasCRD, err := cluster.HasCRD(tc.Context(), tc.Client(), gvk.ServiceMonitor)
	require.NoError(t, err)
	if !hasCRD || tc.MonitoringNamespace == "" {
		t.Skip("RHOBS monitoring is not configured")
	}
	exists, err := cluster.NamespaceExists(tc.Context(), tc.Client(), tc.MonitoringNamespace)
	require.NoError(t, err)
	if !exists {
		t.Skip("monitoring namespace is not installed")
	}

	const monitor = "data-science-pipelines-operator-rhoai-service-monitor"
	tc.EnsureResourceExists(WithMinimalObject(gvk.ServiceMonitor, types.NamespacedName{
		Namespace: tc.MonitoringNamespace, Name: monitor,
	}))
	deployment := tc.EnsureResourceExists(WithMinimalObject(gvk.Deployment, types.NamespacedName{
		Namespace: tc.AppsNamespace, Name: aipipelinesModule.ControllerDeploymentName,
	}))
	account, _, err := unstructured.NestedString(deployment.Object, "spec", "template", "spec", "serviceAccountName")
	require.NoError(t, err)
	require.NotEmpty(t, account)

	for _, check := range []struct {
		namespace   string
		name        string
		verb        string
		subresource string
		allowed     bool
	}{
		{namespace: tc.MonitoringNamespace, verb: "create", subresource: "bearertokenfile", allowed: true},
		{namespace: tc.MonitoringNamespace, name: monitor, verb: "update", subresource: "bearertokenfile", allowed: true},
		{namespace: tc.MonitoringNamespace, name: monitor, verb: "delete", subresource: "crossnamespace", allowed: true},
		{namespace: tc.MonitoringNamespace, name: "unrelated-monitor", verb: "update", subresource: "bearertokenfile"},
		{namespace: metav1.NamespaceSystem, verb: "create", subresource: "bearertokenfile"},
	} {
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   "system:serviceaccount:" + tc.AppsNamespace + ":" + account,
			Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + tc.AppsNamespace, "system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Group:       "authorization.observability.openshift.io",
				Resource:    "servicemonitors",
				Subresource: check.subresource,
				Verb:        check.verb,
				Namespace:   check.namespace,
				Name:        check.name,
			},
		}}
		require.NoError(t, tc.Client().Create(tc.Context(), review))
		require.Equal(t, check.allowed, review.Status.Allowed, "%s %s in %s (%s)", check.verb, check.subresource, check.namespace, check.name)
	}
}

// ValidateUpdateDeploymentResources verifies that the AI Pipelines module
// controller Deployment accepts resource updates.
func (tc *DataSciencePipelinesTestCtx) ValidateUpdateDeploymentResources(t *testing.T) {
	t.Helper()

	skipUnless(t, Smoke)

	deployment := tc.EnsureResourceExists(
		WithMinimalObject(gvk.Deployment, types.NamespacedName{
			Namespace: tc.AppsNamespace,
			Name:      aipipelinesModule.ControllerDeploymentName,
		}),
	)
	tc.validateUpdateDeploymentsResources(t, *deployment)
}

// ValidateConditions validates that the AIPipelines module is ready.
func (tc *DataSciencePipelinesTestCtx) ValidateConditions(t *testing.T) {
	t.Helper()

	skipUnless(t, Smoke)

	tc.ValidateComponentCondition(
		gvk.AIPipelines,
		componentApi.AIPipelinesInstanceName,
		status.ConditionTypeReady,
	)
}

// ValidateOperandsOwnerReferences verifies that the module operator Deployment
// is owned by the Platform CR that renders it, rather than by the module CR.
func (tc *DataSciencePipelinesTestCtx) ValidateOperandsOwnerReferences(t *testing.T) {
	t.Helper()

	skipUnless(t, Smoke)

	tc.EnsureResourceExists(
		WithMinimalObject(gvk.Deployment, types.NamespacedName{
			Namespace: tc.AppsNamespace,
			Name:      aipipelinesModule.ControllerDeploymentName,
		}),
		WithCondition(jq.Match(`.metadata.ownerReferences[0].kind == "Platform"`)),
		WithCustomErrorMsg("AI Pipelines module operator Deployment should be owned by Platform"),
	)
}

// ValidateArgoWorkflowsControllersOptionsV2 ensures the DataSciencePipelines component is ready if the
// argoWorkflowsControllersSpec options are set to "Removed" when using v2 API (aipipelines field).
func (tc *DataSciencePipelinesTestCtx) ValidateArgoWorkflowsControllersOptions(t *testing.T) {
	t.Helper()

	skipUnless(t, Tier1)

	tc.EventuallyResourcePatched(
		WithMinimalObject(gvk.DataScienceCluster, tc.DataScienceClusterNamespacedName),
		WithMutateFunc(testf.Transform(`.spec.components.aipipelines.argoWorkflowsControllers.managementState = "%s"`, operatorv1.Removed)),
		WithCondition(
			And(
				// Verify v2 condition type exists
				jq.Match(`.status.conditions[] | select(.type == "AIPipelinesReady") | .status == "True"`),
				// Verify v1 condition type does NOT exist
				jq.Match(`[.status.conditions[] | select(.type == "DataSciencePipelinesReady")] | length == 0`),
			),
		),
	)
}
