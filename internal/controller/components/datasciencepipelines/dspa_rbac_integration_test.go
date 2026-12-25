//nolint:testpackage
package datasciencepipelines

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"text/template"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/cert"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	componentApi "github.com/opendatahub-io/opendatahub-operator/v2/api/components/v1alpha1"
	dsciv1 "github.com/opendatahub-io/opendatahub-operator/v2/api/dscinitialization/v1"
	"github.com/opendatahub-io/opendatahub-operator/v2/internal/controller/status"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster/gvk"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/actions/deploy"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/reconciler"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/metadata/labels"
	"github.com/opendatahub-io/opendatahub-operator/v2/tests/envtestutil"

	. "github.com/onsi/gomega"
)

const applicationsNamespace = "test-applications"

func TestFirstDSPAGetsGrantAfterCRDInstallation(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, _ := startDSPAGrantTestController(t, nil)

	const (
		project      = "pipeline-project"
		applications = applicationsNamespace
	)

	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: project}})).To(Succeed())
	componentKey := createDSPAGrantTestComponent(t, api)

	g.Eventually(func(g Gomega) {
		current := &componentApi.DataSciencePipelines{}
		g.Expect(api.Get(ctx, componentKey, current)).To(Succeed())
		g.Expect(current.Status.Conditions).To(ContainElement(And(
			HaveField("Type", status.ConditionTypeProvisioningSucceeded),
			HaveField("Status", metav1.ConditionTrue),
		)))
	}, 15*time.Second).Should(Succeed())

	watchCount := reconciler.DynamicWatchResourcesTotal.WithLabelValues(componentApi.DataSciencePipelinesComponentName)
	initialWatches := testutil.ToFloat64(watchCount)

	installDSPATestCRD(t, api)
	g.Eventually(func() float64 {
		return testutil.ToFloat64(watchCount)
	}, 15*time.Second).Should(BeNumerically(">", initialWatches))

	bindingKey := client.ObjectKey{Namespace: project, Name: dspaScopedRoleName}
	g.Expect(k8serr.IsNotFound(api.Get(ctx, bindingKey, &rbacv1.RoleBinding{}))).To(BeTrue())
	g.Expect(api.Create(ctx, grantTestDSPA(project, "first"))).To(Succeed())
	g.Eventually(func(g Gomega) {
		binding := &rbacv1.RoleBinding{}
		g.Expect(api.Get(ctx, bindingKey, binding)).To(Succeed())
		g.Expect(binding.RoleRef).To(Equal(rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: dspaScopedRoleName}))
		g.Expect(binding.Subjects).To(Equal([]rbacv1.Subject{{Kind: "ServiceAccount", Name: dspoServiceAccount, Namespace: applications}}))
	}, 15*time.Second).Should(Succeed())
}

func TestGeneratedDSPAGrantAuthorizesOnlyItsProjectUntilFinalization(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, cfg, _ := startDSPAGrantTestControllerWithConfig(t, nil)
	const (
		project      = "pipeline-project"
		unbound      = "unbound-project"
		statusOnly   = "unsupported-project"
		applications = applicationsNamespace
	)
	for _, namespace := range []string{project, unbound, statusOnly, applications} {
		g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
	}
	g.Expect(api.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name: dspoServiceAccount, Namespace: applications,
	}})).To(Succeed())

	installDSPATestCRD(t, api)
	createDSPAGrantTestComponent(t, api)
	dspa := grantTestDSPA(project, "sample")
	g.Eventually(func() error { return api.Create(ctx, dspa) }, 15*time.Second).Should(Succeed())
	binding := &rbacv1.RoleBinding{}
	bindingKey := client.ObjectKey{Namespace: project, Name: dspaScopedRoleName}
	g.Eventually(func() error { return api.Get(ctx, bindingKey, binding) }, 15*time.Second).Should(Succeed())

	operatorConfig := rest.CopyConfig(cfg)
	operatorConfig.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + applications + ":" + dspoServiceAccount,
		Groups:   []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + applications},
	}
	operator, err := client.New(operatorConfig, client.Options{Scheme: api.Scheme()})
	g.Expect(err).NotTo(HaveOccurred())

	assertStatusOnlyDSPAAccess(t, api, operator, statusOnly)

	role := dspaOperandTestRole(t, project, "scheduled-workflow/role.yaml.tmpl")
	g.Eventually(func() error { return operator.Create(ctx, role) }, 10*time.Second).Should(Succeed())
	roleKey := client.ObjectKeyFromObject(role)
	for _, path := range []string{
		"apiserver/default/role_ds-pipeline.yaml.tmpl",
		"apiserver/default/role_pipeline-runner.yaml.tmpl",
		"workflow-controller/role.yaml.tmpl",
	} {
		operand := dspaOperandTestRole(t, project, path)
		g.Expect(operator.Create(ctx, operand)).To(Succeed(), "create operand Role %s", path)
	}
	credentials := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: project, Name: "credentials"}}
	g.Expect(operator.Create(ctx, credentials)).To(Succeed())
	g.Expect(operator.Get(ctx, client.ObjectKeyFromObject(credentials), &corev1.Secret{})).To(Succeed())
	g.Expect(k8serr.IsForbidden(operator.Get(ctx, client.ObjectKey{Namespace: unbound, Name: credentials.Name}, &corev1.Secret{}))).To(BeTrue())
	g.Expect(k8serr.IsForbidden(operator.List(ctx, &corev1.SecretList{}))).To(BeTrue())
	g.Expect(operator.List(ctx, &appsv1.ReplicaSetList{}, client.InNamespace(project))).To(Succeed())
	g.Expect(operator.List(ctx, &corev1.PodList{}, client.InNamespace(project))).To(Succeed())
	g.Expect(k8serr.IsForbidden(operator.List(ctx, &appsv1.ReplicaSetList{}, client.InNamespace(unbound)))).To(BeTrue())
	g.Expect(k8serr.IsForbidden(operator.List(ctx, &corev1.PodList{}, client.InNamespace(unbound)))).To(BeTrue())
	unboundRole := dspaOperandTestRole(t, unbound, "scheduled-workflow/role.yaml.tmpl")
	g.Expect(k8serr.IsForbidden(operator.Create(ctx, unboundRole))).To(BeTrue())
	excessiveRole := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Namespace: project, Name: "excessive"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"deletecollection"}}},
	}
	g.Expect(k8serr.IsForbidden(operator.Create(ctx, excessiveRole))).To(BeTrue())

	dspa.SetFinalizers([]string{"datasciencepipelinesapplications.opendatahub.io/finalizer"})
	g.Expect(operator.Update(ctx, dspa)).To(Succeed())
	g.Expect(unstructured.SetNestedSlice(dspa.Object, []any{map[string]any{
		"type": "Ready", "status": "True", "reason": "GrantAvailable", "message": "Project grant is active",
		"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
	}}, "status", "conditions")).To(Succeed())
	g.Expect(operator.Status().Update(ctx, dspa)).To(Succeed())

	podLabels := map[string]string{"app": "pipeline-server"}
	server := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: project, Name: "ds-pipeline-sample",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dspa, dspaGVK)},
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: podLabels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "example.invalid/test"}}},
			},
		},
	}
	g.Expect(operator.Create(ctx, server)).To(Succeed())
	g.Expect(api.Delete(ctx, dspa)).To(Succeed())
	// This fixture installs the project grant. DSPA discovery comes from the DSPO overlay.
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(dspa), dspa)).To(Succeed())
	g.Expect(dspa.GetDeletionTimestamp()).NotTo(BeNil())
	g.Expect(operator.Delete(ctx, server, client.PropagationPolicy(metav1.DeletePropagationForeground),
		client.Preconditions{UID: &server.UID})).To(Succeed())

	// Envtest has no garbage collector. Finish the fixture explicitly after verifying that the scoped identity can delete the operand.
	dspa.SetFinalizers(nil)
	g.Expect(operator.Update(ctx, dspa)).To(Succeed())
	g.Eventually(func() bool {
		return k8serr.IsNotFound(api.Get(ctx, bindingKey, binding))
	}, 15*time.Second).Should(BeTrue())
	g.Eventually(func() bool {
		return k8serr.IsForbidden(operator.Get(ctx, roleKey, &rbacv1.Role{}))
	}, 10*time.Second).Should(BeTrue())
}

func assertStatusOnlyDSPAAccess(t *testing.T, api, operator client.Client, namespace string) {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()
	dspa := grantTestDSPA(namespace, "unsupported")
	g.Expect(unstructured.SetNestedField(dspa.Object, "unsupported", "spec", "dspVersion")).To(Succeed())
	g.Expect(unstructured.SetNestedField(dspa.Object, "example.invalid/minio", "spec", "objectStorage", "minio", "image")).To(Succeed())
	g.Expect(api.Create(ctx, dspa)).To(Succeed())
	g.Expect(unstructured.SetNestedSlice(dspa.Object, []any{map[string]any{
		"type": "Ready", "status": "False", "reason": "UnsupportedVersion", "message": "Unsupported DSP version",
		"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
	}}, "status", "conditions")).To(Succeed())
	g.Eventually(func() error { return operator.Status().Update(ctx, dspa) }, 15*time.Second).Should(Succeed())
	g.Expect(k8serr.IsForbidden(operator.List(ctx, &corev1.SecretList{}, client.InNamespace(namespace)))).To(BeTrue())
	g.Expect(k8serr.IsForbidden(operator.Update(ctx, dspa))).To(BeTrue())
}

func TestScopedDSPAIsFinalizedAfterNamespaceDeletionRemovesItsGrant(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, cfg, quiesce := startDSPAGrantTestControllerWithConfig(t, nil)
	const project, applications = "terminating-project", applicationsNamespace
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: project}}
	g.Expect(api.Create(ctx, namespace)).To(Succeed())
	g.Expect(api.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: project, Name: "default"}})).To(Succeed())
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: applications}})).To(Succeed())
	dspo := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: applications, Name: dspoServiceAccount}}
	g.Expect(api.Create(ctx, dspo)).To(Succeed())
	installDSPATestCRD(t, api)
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	manager := confirmScopedRuntimeForEnvtest(t, api, applications)
	createReadyWebhookEndpoint(t, api, manager)
	rr := &types.ReconciliationRequest{
		Client: api, Instance: instance, Manifests: []types.ManifestInfo{{SourcePath: scopedRHOAIOverlay}},
		DSCI: &dsciv1.DSCInitialization{Spec: dsciv1.DSCInitializationSpec{ApplicationsNamespace: applications}},
	}
	addRenderedDSPO(t, rr, true)
	dspa := grantTestDSPA(project, "sample")
	dspa.SetFinalizers([]string{"datasciencepipelinesapplications.opendatahub.io/finalizer", "example.test/other"})
	g.Expect(api.Create(ctx, dspa)).To(Succeed())
	dspaKey := client.ObjectKeyFromObject(dspa)
	otherDSPA := grantTestDSPA(applications, "active-project-deletion")
	otherDSPA.SetFinalizers([]string{dspoDSPAFinalizer})
	g.Expect(api.Create(ctx, otherDSPA)).To(Succeed())
	g.Expect(api.Delete(ctx, otherDSPA)).To(Succeed())
	_, registrations := platformWebhookResources(applications, nil)
	for _, registration := range registrations {
		createWebhookFixture(ctx, g, api, instance, registration)
	}
	registrationKey := client.ObjectKey{Name: pipelineVersionWebhookName}
	nativePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: project, Name: "old-native-api", Labels: map[string]string{"component": "data-science-pipelines"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "ds-pipeline-api-server", Image: "example.invalid/test", Args: []string{"--pipelinesStoreKubernetes=true"},
		}}},
	}
	g.Expect(api.Create(ctx, nativePod)).To(Succeed())
	binding := &rbacv1.RoleBinding{}
	bindingKey := client.ObjectKey{Namespace: project, Name: dspaScopedRoleName}
	g.Eventually(func() error { return api.Get(ctx, bindingKey, binding) }, 15*time.Second).Should(Succeed())
	// The live controller has converged the grant; hand-drive the rollout
	// from here so it does not race the test's own fixture writes.
	quiesce()

	// Envtest has no namespace controller. Drive the order it can use by
	// marking the namespace for deletion and removing the binding first.
	g.Expect(api.Delete(ctx, namespace)).To(Succeed())
	g.Expect(api.Delete(ctx, binding)).To(Succeed())

	// The namespace controller need not mark the DSPA for deletion before
	// removing other objects. The native pod still needs admission here.
	g.Expect(completeScopedDSPORollout(ctx, rr, api, false)).To(Succeed())
	g.Expect(api.Get(ctx, registrationKey, &admissionregistrationv1.ValidatingWebhookConfiguration{})).To(Succeed())
	g.Expect(api.Get(ctx, dspaKey, dspa)).To(Succeed())
	g.Expect(dspa.GetDeletionTimestamp()).To(BeNil())
	g.Expect(dspa.GetFinalizers()).To(ConsistOf(dspoDSPAFinalizer, "example.test/other"))

	g.Expect(api.Delete(ctx, dspa)).To(Succeed())
	g.Expect(api.Get(ctx, dspaKey, dspa)).To(Succeed())
	g.Expect(dspa.GetDeletionTimestamp()).NotTo(BeNil())
	replacement := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: project, Name: binding.Name},
		RoleRef:    binding.RoleRef, Subjects: binding.Subjects,
	}
	g.Expect(k8serr.IsForbidden(api.Create(ctx, replacement))).To(BeTrue())

	operatorConfig := rest.CopyConfig(cfg)
	operatorConfig.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + applications + ":" + dspoServiceAccount,
		Groups:   []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + applications},
	}
	operator, err := client.New(operatorConfig, client.Options{Scheme: api.Scheme()})
	g.Expect(err).NotTo(HaveOccurred())
	g.Eventually(func() bool { return k8serr.IsForbidden(operator.Update(ctx, dspa.DeepCopy())) }, 10*time.Second).Should(BeTrue())

	g.Expect(configureDSPANamespaceGrants(api)(ctx, rr)).To(Succeed())
	g.Expect(completeScopedDSPORollout(ctx, rr, api, false)).To(Succeed())
	g.Expect(api.Get(ctx, dspaKey, dspa)).To(Succeed())
	g.Expect(dspa.GetFinalizers()).To(ContainElement("datasciencepipelinesapplications.opendatahub.io/finalizer"))
	g.Expect(api.Get(ctx, registrationKey, &admissionregistrationv1.ValidatingWebhookConfiguration{})).To(Succeed())
	g.Expect(api.Delete(ctx, nativePod)).To(Succeed())
	g.Expect(completeScopedDSPORollout(ctx, rr, api, false)).To(Succeed())
	g.Expect(api.Get(ctx, dspaKey, dspa)).To(Succeed())
	g.Expect(dspa.GetFinalizers()).To(Equal([]string{"example.test/other"}))
	// Component-lifecycle admission persists after the native API drains.
	g.Expect(api.Get(ctx, registrationKey, &admissionregistrationv1.ValidatingWebhookConfiguration{})).To(Succeed())
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(otherDSPA), otherDSPA)).To(Succeed())
	g.Expect(otherDSPA.GetFinalizers()).To(ContainElement(dspoDSPAFinalizer))
}

func TestScopedWebhookPersistsWhileNativePodsDrainAfterLastDSPADisappears(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, quiesce := startDSPAGrantTestController(t, nil)
	const project, applications = "draining-project", applicationsNamespace
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: project}}
	g.Expect(api.Create(ctx, namespace)).To(Succeed())
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: applications}})).To(Succeed())
	g.Expect(api.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: project, Name: "default"}})).To(Succeed())
	g.Expect(api.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: applications, Name: dspoServiceAccount}})).To(Succeed())
	installDSPATestCRD(t, api)
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	manager := confirmScopedRuntimeForEnvtest(t, api, applications)
	createReadyWebhookEndpoint(t, api, manager)
	rr := &types.ReconciliationRequest{
		Client: api, Instance: instance, Manifests: []types.ManifestInfo{{SourcePath: scopedRHOAIOverlay}},
		DSCI: &dsciv1.DSCInitialization{Spec: dsciv1.DSCInitializationSpec{ApplicationsNamespace: applications}},
	}
	addRenderedDSPO(t, rr, true)

	dspa := grantTestDSPA(project, "sample")
	dspa.SetFinalizers([]string{dspoDSPAFinalizer})
	g.Expect(api.Create(ctx, dspa)).To(Succeed())
	nativePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: project, Name: "draining-native-api", Finalizers: []string{"example.test/drain"},
			Labels: map[string]string{"component": "data-science-pipelines"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "ds-pipeline-api-server", Image: "example.invalid/test", Args: []string{"--pipelinesStoreKubernetes=true"},
		}}},
	}
	unrelatedPod := nativePod.DeepCopy()
	unrelatedPod.Name = "unrelated-pod"
	unrelatedPod.Labels["component"] = "unrelated"
	g.Expect(api.Create(ctx, unrelatedPod)).To(Succeed())
	g.Expect(api.Create(ctx, nativePod)).To(Succeed())
	binding := &rbacv1.RoleBinding{}
	bindingKey := client.ObjectKey{Namespace: project, Name: dspaScopedRoleName}
	g.Eventually(func() error { return api.Get(ctx, bindingKey, binding) }, 15*time.Second).Should(Succeed())
	// The live controller has converged the grant; hand-drive the rollout
	// from here so it does not race the test's own fixture writes.
	quiesce()
	rbac, registrations := platformWebhookResources(applications, nil)
	for _, obj := range append(rbac, registrations...) {
		createWebhookFixture(ctx, g, api, instance, obj)
	}

	// Drive the namespace-controller ordering explicitly. The Deployment and
	// ReplicaSet have already disappeared, but a native pod is still draining.
	g.Expect(api.Delete(ctx, namespace)).To(Succeed())
	g.Expect(api.Delete(ctx, nativePod, client.GracePeriodSeconds(0))).To(Succeed())
	g.Expect(api.Delete(ctx, dspa)).To(Succeed())
	g.Expect(api.Get(ctx, bindingKey, binding)).To(Succeed())
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(dspa), dspa)).To(Succeed())
	dspa.SetFinalizers(nil)
	g.Expect(api.Update(ctx, dspa)).To(Succeed())
	g.Expect(k8serr.IsNotFound(api.Get(ctx, client.ObjectKeyFromObject(dspa), dspa))).To(BeTrue())

	g.Expect(completeScopedDSPORollout(ctx, rr, api, false)).To(Succeed())
	for _, registration := range registrations {
		g.Expect(api.Get(ctx, client.ObjectKeyFromObject(registration), registration)).To(Succeed())
	}
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(nativePod), nativePod)).To(Succeed())
	nativePod.Finalizers = nil
	g.Expect(api.Update(ctx, nativePod)).To(Succeed())
	g.Expect(completeScopedDSPORollout(ctx, rr, api, false)).To(Succeed())
	// Component-lifecycle admission persists after the last consumer drains.
	for _, obj := range append(registrations, rbac...) {
		g.Expect(api.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
	}
}

func TestScopedWebhookContinuesWhenTerminatingProjectCleanupFails(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, quiesce := startDSPAGrantTestController(t, nil)
	const draining, healthy, applications = "draining-project", "healthy-project", applicationsNamespace
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: draining}}
	g.Expect(api.Create(ctx, namespace)).To(Succeed())
	for _, name := range []string{healthy, applications} {
		g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
	}
	g.Expect(api.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Namespace: applications, Name: dspoServiceAccount,
	}})).To(Succeed())
	installDSPATestCRD(t, api)
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	manager := confirmScopedRuntimeForEnvtest(t, api, applications)

	deletingDSPA := grantTestDSPA(draining, "sample")
	deletingDSPA.SetFinalizers([]string{dspoDSPAFinalizer})
	g.Expect(api.Create(ctx, deletingDSPA)).To(Succeed())
	g.Expect(api.Delete(ctx, namespace)).To(Succeed())
	g.Expect(api.Delete(ctx, deletingDSPA)).To(Succeed())

	nativeDSPA := grantTestDSPA(healthy, "native")
	g.Expect(unstructured.SetNestedField(nativeDSPA.Object, "example.invalid/minio", "spec", "objectStorage", "minio", "image")).To(Succeed())
	g.Expect(unstructured.SetNestedField(nativeDSPA.Object, "kubernetes", "spec", "apiServer", "pipelineStore")).To(Succeed())
	g.Expect(api.Create(ctx, nativeDSPA)).To(Succeed())
	createReadyWebhookEndpoint(t, api, manager)

	legacyRoleName := LegacyComponentName + "-manager-role"
	legacyBinding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: legacyRoleName + "binding"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: legacyRoleName},
	}
	g.Expect(ctrl.SetControllerReference(instance, legacyBinding, api.Scheme())).To(Succeed())
	g.Expect(api.Create(ctx, legacyBinding)).To(Succeed())

	blocked := &terminatingProjectFailure{Client: api, project: draining, rejectFinalizer: true}
	rr := &types.ReconciliationRequest{
		Client: blocked, Instance: instance, Manifests: []types.ManifestInfo{{SourcePath: scopedRHOAIOverlay}},
		DSCI: &dsciv1.DSCInitialization{Spec: dsciv1.DSCInitializationSpec{ApplicationsNamespace: applications}},
	}
	addRenderedDSPO(t, rr, true)
	quiesce()
	key := client.ObjectKey{Name: pipelineVersionWebhookName}
	mutating := &admissionregistrationv1.MutatingWebhookConfiguration{}
	validating := &admissionregistrationv1.ValidatingWebhookConfiguration{}

	g.Expect(completeScopedDSPORollout(ctx, rr, blocked, true)).To(MatchError(ContainSubstring("finalizer write failed")))
	g.Expect(api.Get(ctx, key, mutating)).To(Succeed())
	g.Expect(api.Get(ctx, key, validating)).To(Succeed())
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(legacyBinding), legacyBinding)).To(Succeed())

	// Unknown Pod drain allows provisioning for a positively identified consumer.
	blocked.rejectFinalizer = false
	blocked.rejectPodList = true
	g.Expect(api.Delete(ctx, mutating)).To(Succeed())
	g.Expect(completeScopedDSPORollout(ctx, rr, blocked, true)).To(MatchError(ContainSubstring("pod list failed")))
	g.Expect(api.Get(ctx, key, mutating)).To(Succeed())

	g.Expect(api.Delete(ctx, nativeDSPA)).To(Succeed())
	g.Expect(completeScopedDSPORollout(ctx, rr, blocked, true)).To(MatchError(ContainSubstring("pod list failed")))
	g.Expect(api.Get(ctx, key, mutating)).To(Succeed())
	g.Expect(api.Get(ctx, key, validating)).To(Succeed())
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(legacyBinding), legacyBinding)).To(Succeed())
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(deletingDSPA), deletingDSPA)).To(Succeed())

	blocked.rejectPodList = false
	g.Expect(completeScopedDSPORollout(ctx, rr, blocked, true)).To(Succeed())
	// Legacy bindings retire after the gate; the component-lifecycle
	// admission persists even with every consumer gone.
	g.Expect(k8serr.IsNotFound(api.Get(ctx, client.ObjectKeyFromObject(legacyBinding), legacyBinding))).To(BeTrue())
	g.Expect(k8serr.IsNotFound(api.Get(ctx, client.ObjectKeyFromObject(deletingDSPA), deletingDSPA))).To(BeTrue())
	g.Expect(api.Get(ctx, key, mutating)).To(Succeed())
	g.Expect(api.Get(ctx, key, validating)).To(Succeed())
}

type terminatingProjectFailure struct {
	client.Client
	project         string
	rejectFinalizer bool
	rejectPodList   bool
}

func (c *terminatingProjectFailure) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if c.rejectFinalizer && obj.GetNamespace() == c.project && obj.GetObjectKind().GroupVersionKind() == dspaGVK {
		return k8serr.NewConflict(dspaGVK.GroupVersion().WithResource("datasciencepipelinesapplications").GroupResource(),
			obj.GetName(), errors.New("finalizer write failed"))
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func (c *terminatingProjectFailure) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, pods := list.(*corev1.PodList); pods && c.rejectPodList && (&client.ListOptions{}).ApplyOptions(opts).Namespace == c.project {
		return errors.New("pod list failed")
	}
	return c.Client.List(ctx, list, opts...)
}

func createReadyWebhookDeployment(t *testing.T, api client.Client, manager *appsv1.Deployment) *appsv1.Deployment {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()
	labels := map[string]string{"app": sharedWebhookName}
	backend := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: manager.Namespace, Name: sharedWebhookName,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(manager, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "webhook", Image: "example.invalid/test"}}},
			},
		},
	}
	g.Expect(api.Create(ctx, backend)).To(Succeed())
	backend.Status.ObservedGeneration = backend.Generation
	backend.Status.Replicas = 1
	backend.Status.ReadyReplicas = 1
	backend.Status.AvailableReplicas = 1
	g.Expect(api.Status().Update(ctx, backend)).To(Succeed())
	return backend
}

func createSharedWebhookAccountForEnvtest(t *testing.T, api client.Client, manager *appsv1.Deployment) {
	t.Helper()
	g := NewWithT(t)
	g.Expect(api.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Namespace: manager.Namespace, Name: sharedWebhookName,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(manager, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
	}})).To(Succeed())
}

func createReadyWebhookEndpoint(t *testing.T, api client.Client, manager *appsv1.Deployment) {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()
	createSharedWebhookAccountForEnvtest(t, api, manager)
	backend := createReadyWebhookDeployment(t, api, manager)
	publishWebhookEndpoint(t, api, backend)
	bundle, _, err := cert.GenerateSelfSignedCertKey("localhost", nil, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(api.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: manager.Namespace, Name: sharedWebhookCAConfigMap},
		Data:       map[string]string{sharedWebhookCAKey: string(bundle)},
	})).To(Succeed())
}

func publishWebhookEndpoint(t *testing.T, api client.Client, backend *appsv1.Deployment) {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()
	key := client.ObjectKeyFromObject(backend)
	service := &corev1.Service{}
	err := api.Get(ctx, key, service)
	if k8serr.IsNotFound(err) {
		g.Expect(api.Create(ctx, &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, OwnerReferences: backend.OwnerReferences},
			Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "webhook", Port: sharedWebhookPort}}},
		})).To(Succeed())
	} else {
		g.Expect(err).NotTo(HaveOccurred())
	}

	replicaSet := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: key.Namespace, GenerateName: "webhook-",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(backend, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
		},
		Spec: appsv1.ReplicaSetSpec{Selector: backend.Spec.Selector, Template: backend.Spec.Template},
	}
	g.Expect(api.Create(ctx, replicaSet)).To(Succeed())
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: key.Namespace, GenerateName: "webhook-",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(replicaSet, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
		},
		Spec: backend.Spec.Template.Spec,
	}
	g.Expect(api.Create(ctx, pod)).To(Succeed())

	endpoints := &corev1.Endpoints{}
	err = api.Get(ctx, key, endpoints)
	endpoints.Subsets = []corev1.EndpointSubset{{
		Addresses: []corev1.EndpointAddress{{IP: "192.0.2.1", TargetRef: &corev1.ObjectReference{
			Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID,
		}}},
		Ports: []corev1.EndpointPort{{Name: "webhook", Port: sharedWebhookPort}},
	}}
	if k8serr.IsNotFound(err) {
		endpoints.Name, endpoints.Namespace = key.Name, key.Namespace
		g.Expect(api.Create(ctx, endpoints)).To(Succeed())
	} else {
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(api.Update(ctx, endpoints)).To(Succeed())
	}
}

func createScopedManagerForEnvtest(t *testing.T, api client.Client, namespace string) *appsv1.Deployment {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()
	podLabels := map[string]string{"app": "scoped-dspo"}
	containers := []corev1.Container{{
		Name: "manager", Image: "example.invalid/test", Env: []corev1.EnvVar{{Name: "DSPO_PLATFORM_MANAGED_RBAC", Value: "true"}},
	}}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: dspoServiceAccount},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: podLabels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec:       corev1.PodSpec{Containers: containers, ServiceAccountName: dspoServiceAccount},
			},
		},
	}
	g.Expect(api.Create(ctx, deployment)).To(Succeed())
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	g.Expect(api.Status().Update(ctx, deployment)).To(Succeed())
	return deployment
}

func confirmScopedRuntimeForEnvtest(t *testing.T, api client.Client, namespace string) *appsv1.Deployment {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()
	deployment := createScopedManagerForEnvtest(t, api, namespace)
	podLabels := deployment.Spec.Selector.MatchLabels
	containers := deployment.Spec.Template.Spec.Containers
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "scoped-dspo", Labels: podLabels},
		Spec:       corev1.PodSpec{Containers: containers, ServiceAccountName: dspoServiceAccount},
	}
	g.Expect(api.Create(ctx, pod)).To(Succeed())
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	g.Expect(api.Status().Update(ctx, pod)).To(Succeed())
	g.Expect(api.Create(ctx, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "data-science-pipelines-operator-scoped-rbac"},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: new(pod.Name + "/" + string(pod.UID))},
	})).To(Succeed())
	return deployment
}

func dspaOperandTestRole(t *testing.T, namespace, path string) *rbacv1.Role {
	t.Helper()
	g := NewWithT(t)
	root, err := envtestutil.FindProjectRoot()
	g.Expect(err).NotTo(HaveOccurred())
	roleTemplate, err := template.ParseFiles(filepath.Join(root, "prefetched-manifests", "datasciencepipelines", "internal", path))
	g.Expect(err).NotTo(HaveOccurred())
	var rendered bytes.Buffer
	g.Expect(roleTemplate.Execute(&rendered, map[string]string{
		"ScheduledWorkflowDefaultResourceName": "ds-pipeline-scheduledworkflow-sample",
		"Namespace":                            namespace,
		"Name":                                 "sample",
		"APIServerDefaultResourceName":         "ds-pipeline-sample",
	})).To(Succeed())
	role := &rbacv1.Role{}
	g.Expect(yaml.UnmarshalStrict(rendered.Bytes(), role)).To(Succeed())
	// The prefetched manifests still carry the legacy roles. Match the scoped
	// DSPO templates, which delegate cluster-level reviews separately and
	// grant the pipeline runner access only to namespaced claims.
	switch path {
	case "apiserver/default/role_ds-pipeline.yaml.tmpl":
		role.Rules = slices.DeleteFunc(role.Rules, func(rule rbacv1.PolicyRule) bool {
			return slices.Equal(rule.Resources, []string{"subjectaccessreviews"}) ||
				slices.Equal(rule.Resources, []string{"tokenreviews"})
		})
	case "apiserver/default/role_pipeline-runner.yaml.tmpl":
		for i := range role.Rules {
			role.Rules[i].Resources = slices.DeleteFunc(role.Rules[i].Resources, func(resource string) bool {
				return resource == "persistentvolumes"
			})
		}
	}
	return role
}

func TestDSPAWatchRegistersDespiteProjectGrantFailure(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, _ := startDSPAGrantTestController(t, func(config *rest.Config, options client.Options) (client.Client, error) {
		base, err := client.New(config, options)
		if err != nil {
			return nil, err
		}

		return &rejectRoleBindingCreate{Client: base}, nil
	})

	installDSPATestCRD(t, api)

	for _, namespace := range []string{firstGrantProject, "healthy-project"} {
		g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
	}

	g.Eventually(func() error {
		return api.Create(ctx, grantTestDSPA(firstGrantProject, "sample"))
	}, 15*time.Second).Should(Succeed())

	watchCount := reconciler.DynamicWatchResourcesTotal.WithLabelValues(componentApi.DataSciencePipelinesComponentName)
	initialWatches := testutil.ToFloat64(watchCount)
	componentKey := createDSPAGrantTestComponent(t, api)

	g.Eventually(func(g Gomega) {
		current := &componentApi.DataSciencePipelines{}
		g.Expect(api.Get(ctx, componentKey, current)).To(Succeed())
		g.Expect(current.Status.Conditions).To(ContainElement(And(
			HaveField("Type", status.ConditionTypeProvisioningSucceeded),
			HaveField("Status", metav1.ConditionFalse),
			HaveField("Message", ContainSubstring(firstGrantProject)),
		)))
	}, 15*time.Second).Should(Succeed())
	g.Eventually(func() float64 {
		return testutil.ToFloat64(watchCount)
	}, 5*time.Second).Should(BeNumerically(">", initialWatches), "the watch must register while the project error persists")

	g.Expect(api.Create(ctx, grantTestDSPA("healthy-project", "sample"))).To(Succeed())

	bindingKey := client.ObjectKey{Namespace: "healthy-project", Name: dspaScopedRoleName}

	g.Eventually(func() error {
		return api.Get(ctx, bindingKey, &rbacv1.RoleBinding{})
	}, 15*time.Second).Should(Succeed())
}

func TestDSPAProjectGrantIsRestoredOutsideTheRoleBindingCache(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, _ := startDSPAGrantTestController(t, nil)

	const project = "active-project"
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: project}})).To(Succeed())
	installDSPATestCRD(t, api)

	g.Eventually(func() error {
		return api.Create(ctx, grantTestDSPA(project, "sample"))
	}, 15*time.Second).Should(Succeed())
	createDSPAGrantTestComponent(t, api)

	key := client.ObjectKey{Namespace: project, Name: dspaScopedRoleName}
	grant := &rbacv1.RoleBinding{}
	g.Eventually(func() error {
		return api.Get(ctx, key, grant)
	}, 15*time.Second).Should(Succeed())
	originalUID := grant.UID

	// Let the initial watch events drain before testing unprompted repair.
	g.Consistently(func(g Gomega) {
		g.Expect(api.Get(ctx, key, grant)).To(Succeed())
		g.Expect(grant.UID).To(Equal(originalUID))
	}, 2*time.Second, 100*time.Millisecond).Should(Succeed())
	g.Expect(api.Delete(ctx, grant)).To(Succeed())

	// Repair rides only on the 30s requeue (the binding is outside the cache),
	// so leave headroom beyond a single requeue cycle.
	g.Eventually(func(g Gomega) {
		repaired := &rbacv1.RoleBinding{}
		g.Expect(api.Get(ctx, key, repaired)).To(Succeed())
		g.Expect(repaired.UID).NotTo(Equal(originalUID))
	}, 90*time.Second).Should(Succeed())
}

func startDSPAGrantTestController(t *testing.T, newClient client.NewClientFunc) (client.Client, func()) {
	t.Helper()
	api, _, quiesce := startDSPAGrantTestControllerWithConfig(t, newClient)
	return api, quiesce
}

func startDSPAGrantTestControllerWithConfig(t *testing.T, newClient client.NewClientFunc) (client.Client, *rest.Config, func()) {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()
	root, err := envtestutil.FindProjectRoot()
	g.Expect(err).NotTo(HaveOccurred())

	s := runtime.NewScheme()
	g.Expect(scheme.AddToScheme(s)).To(Succeed())
	g.Expect(extv1.AddToScheme(s)).To(Succeed())
	g.Expect(componentApi.AddToScheme(s)).To(Succeed())
	g.Expect(dsciv1.AddToScheme(s)).To(Succeed())

	crdDir := filepath.Join(root, "config", "crd", "bases")
	env := &envtest.Environment{Scheme: s, CRDDirectoryPaths: []string{
		filepath.Join(crdDir, "components.platform.opendatahub.io_datasciencepipelines.yaml"),
		filepath.Join(crdDir, "dscinitialization.opendatahub.io_dscinitializations.yaml"),
	}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	g.Expect(err).NotTo(HaveOccurred())
	t.Cleanup(func() { g.Expect(env.Stop()).To(Succeed()) })

	api, err := client.New(cfg, client.Options{Scheme: s})
	g.Expect(err).NotTo(HaveOccurred())
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     s,
		Metrics:    server.Options{BindAddress: "0"},
		NewClient:  newClient,
		Controller: config.Controller{SkipNameValidation: new(true)},
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&rbacv1.RoleBinding{}: {Namespaces: map[string]cache.Config{applicationsNamespace: {}}},
		}},
	})
	g.Expect(err).NotTo(HaveOccurred())
	// The production render action would render the scoped DSPO manifests;
	// the test chain has no render step, so stub the rendered output after
	// deploy for the grant action to detect platform-managed mode.
	renderScoped := func(ctx context.Context, rr *types.ReconciliationRequest) error {
		addRenderedDSPO(t, rr, true)
		return nil
	}
	builder := reconciler.ReconcilerFor(mgr, &componentApi.DataSciencePipelines{}).
		Owns(&rbacv1.RoleBinding{}).
		WithAction(addDSPANamespaceRole).
		WithAction(deploy.NewAction()).
		WithAction(renderScoped)
	g.Expect(buildDSPAWatchReconciler(ctx, mgr, builder)).To(Succeed())

	managerCtx, stop := context.WithCancel(ctx)

	managerDone := make(chan error, 1)
	go func() { managerDone <- mgr.Start(managerCtx) }()

	var quiesceOnce sync.Once
	quiesce := func() {
		quiesceOnce.Do(func() {
			stop()
			g.Eventually(managerDone, 10*time.Second).Should(Receive(Succeed()))
		})
	}
	t.Cleanup(quiesce)

	return api, cfg, quiesce
}

func installDSPATestCRD(t *testing.T, api client.Client) {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()
	root, err := envtestutil.FindProjectRoot()
	g.Expect(err).NotTo(HaveOccurred())

	crdPath := filepath.Join(root, "prefetched-manifests", "datasciencepipelines", "crd", "bases",
		"datasciencepipelinesapplications.opendatahub.io_datasciencepipelinesapplications.yaml")
	crdYAML, err := os.ReadFile(crdPath)
	g.Expect(err).NotTo(HaveOccurred())
	crd := &extv1.CustomResourceDefinition{}
	g.Expect(yaml.Unmarshal(crdYAML, crd)).To(Succeed())
	crd.Labels = map[string]string{labels.ODH.Component(LegacyComponentName): labels.True}
	g.Expect(api.Create(ctx, crd)).To(Succeed())
}

func createDSPAGrantTestComponent(t *testing.T, api client.Client) client.ObjectKey {
	t.Helper()
	g := NewWithT(t)
	ctx := t.Context()
	dsci := &dsciv1.DSCInitialization{ObjectMeta: metav1.ObjectMeta{Name: "default-dsci"}}
	dsci.Spec.ApplicationsNamespace = applicationsNamespace
	g.Expect(api.Create(ctx, dsci)).To(Succeed())
	componentKey := client.ObjectKey{Name: componentApi.DataSciencePipelinesInstanceName}
	g.Expect(api.Create(ctx, &componentApi.DataSciencePipelines{ObjectMeta: metav1.ObjectMeta{Name: componentKey.Name}})).To(Succeed())
	return componentKey
}

// createWebhookFixture creates a shared-webhook object the test controls,
// tolerating a live-controller-created duplicate. A pre-existing registration
// is verified to point at the same Service; RBAC objects carry no Service
// and are not compared.
func createWebhookFixture(ctx context.Context, g Gomega, api client.Client, instance *componentApi.DataSciencePipelines, obj client.Object) {
	g.Expect(ctrl.SetControllerReference(instance, obj, api.Scheme())).To(Succeed())
	if err := api.Create(ctx, obj); err != nil {
		if !k8serr.IsAlreadyExists(err) {
			g.Expect(err).NotTo(HaveOccurred())
		}
		var current, desired *admissionregistrationv1.ServiceReference
		switch webhook := obj.(type) {
		case *admissionregistrationv1.MutatingWebhookConfiguration:
			existing := &admissionregistrationv1.MutatingWebhookConfiguration{}
			g.Expect(api.Get(ctx, client.ObjectKeyFromObject(webhook), existing)).To(Succeed())
			g.Expect(existing.Webhooks).NotTo(BeEmpty())
			g.Expect(existing.Webhooks[0].ClientConfig.Service).NotTo(BeNil())
			current, desired = existing.Webhooks[0].ClientConfig.Service, webhook.Webhooks[0].ClientConfig.Service
		case *admissionregistrationv1.ValidatingWebhookConfiguration:
			existing := &admissionregistrationv1.ValidatingWebhookConfiguration{}
			g.Expect(api.Get(ctx, client.ObjectKeyFromObject(webhook), existing)).To(Succeed())
			g.Expect(existing.Webhooks).NotTo(BeEmpty())
			g.Expect(existing.Webhooks[0].ClientConfig.Service).NotTo(BeNil())
			current, desired = existing.Webhooks[0].ClientConfig.Service, webhook.Webhooks[0].ClientConfig.Service
		}
		if current != nil {
			g.Expect(*current).To(Equal(*desired))
		}
	}
}
