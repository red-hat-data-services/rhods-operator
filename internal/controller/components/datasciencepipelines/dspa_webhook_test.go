//nolint:testpackage
package datasciencepipelines

import (
	"context"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/cert"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	componentApi "github.com/opendatahub-io/opendatahub-operator/v2/api/components/v1alpha1"
	dsciv1 "github.com/opendatahub-io/opendatahub-operator/v2/api/dscinitialization/v1"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster/gvk"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"

	. "github.com/onsi/gomega"
)

func TestPlatformTakesOverLegacyCreatedWebhookSet(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, _ := startDSPAGrantTestController(t, nil)
	const namespace = applicationsNamespace
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	rr := &types.ReconciliationRequest{Client: api, Instance: instance}
	// State 1 leaves a fully legacy-owned webhook set: every object carries
	// the manifestival marker and a controller reference to the live DSPO
	// manager Deployment. The scoped platform must take the set over cleanly.
	manager := createScopedManagerForEnvtest(t, api, namespace)
	owner := metav1.NewControllerRef(manager, appsv1.SchemeGroupVersion.WithKind("Deployment"))
	namespaced := func() metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: sharedWebhookName, Namespace: namespace,
			OwnerReferences: []metav1.OwnerReference{*owner},
			Annotations:     map[string]string{manifestivalAnnotation: manifestivalMarker}}
	}
	clusterScoped := func() metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: sharedWebhookName,
			OwnerReferences: []metav1.OwnerReference{*owner},
			Annotations:     map[string]string{manifestivalAnnotation: manifestivalMarker}}
	}
	backend := &appsv1.Deployment{
		ObjectMeta: namespaced(),
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": sharedWebhookName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": sharedWebhookName}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "manager", Image: "example.invalid/webhook",
				}}},
			},
		},
	}
	account := &corev1.ServiceAccount{ObjectMeta: namespaced()}
	service := &corev1.Service{ObjectMeta: namespaced(), Spec: corev1.ServiceSpec{
		Ports: []corev1.ServicePort{{Port: 8443}},
	}}
	role := &rbacv1.ClusterRole{ObjectMeta: clusterScoped(), Rules: []rbacv1.PolicyRule{{
		APIGroups: []string{"pipelines.kubeflow.org"}, Resources: []string{"pipelines"}, Verbs: []string{"get"},
	}}}
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: clusterScoped(), RoleRef: rbacv1.RoleRef{
		APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: sharedWebhookName,
	}}
	// Legacy DSPO's admission registrations carry the full webhook spec; build
	// them from the platform's own templates to get valid shapes, then stamp
	// the legacy ownership and CA bundle on top.
	_, registrations := platformWebhookResources(namespace, nil)
	mutating, _ := registrations[0].(*admissionregistrationv1.MutatingWebhookConfiguration)
	validating, _ := registrations[1].(*admissionregistrationv1.ValidatingWebhookConfiguration)
	g.Expect(mutating).NotTo(BeNil())
	g.Expect(validating).NotTo(BeNil())
	for _, object := range []client.Object{mutating, validating} {
		object.SetOwnerReferences([]metav1.OwnerReference{*owner})
		object.SetAnnotations(map[string]string{manifestivalAnnotation: manifestivalMarker})
	}
	mutating.Webhooks[0].ClientConfig.CABundle = []byte("legacy-ca")
	validating.Webhooks[0].ClientConfig.CABundle = []byte("legacy-ca")
	for _, object := range []client.Object{backend, account, service, role, binding, mutating, validating} {
		g.Expect(api.Create(ctx, object)).To(Succeed())
	}

	dspa := grantTestDSPA("project", "native")
	dspa.SetUID("native-dspa")
	dspa.SetFinalizers([]string{dspoDSPAFinalizer})
	g.Expect(unstructured.SetNestedField(dspa.Object, "kubernetes", "spec", "apiServer", "pipelineStore")).To(Succeed())
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: dspa.GetNamespace()}})).To(Succeed())
	server := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: dspa.GetNamespace(), Name: "ds-pipeline-native",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dspa, dspaGVK)},
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ds-pipeline-native"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ds-pipeline-native"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "ds-pipeline-api-server", Image: "example.invalid/test",
					Args: []string{"--pipelinesStoreKubernetes=true"},
				}}},
			},
		},
	}
	g.Expect(api.Create(ctx, server)).To(Succeed())

	g.Expect(reconcilePlatformWebhook(ctx, rr, api, manager)).To(Succeed())

	// The platform now owns the RBAC and admission set.
	for _, object := range []client.Object{role, binding, mutating, validating} {
		g.Expect(api.Get(ctx, client.ObjectKeyFromObject(object), object)).To(Succeed())
		g.Expect(metav1.IsControlledBy(object, rr.Instance)).To(BeTrue(),
			"the platform must adopt %s", object.GetObjectKind().GroupVersionKind().Kind)
	}
	// The takeover must not drop the legacy-served CA bundle from admission.
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(mutating), mutating)).To(Succeed())
	g.Expect(mutating.Webhooks[0].ClientConfig.CABundle).To(Equal([]byte("legacy-ca")))
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(mutating), validating)).To(Succeed())
	g.Expect(validating.Webhooks[0].ClientConfig.CABundle).To(Equal([]byte("legacy-ca")))
}

func TestPlatformRefusesUnmarkedWebhookRBACFromAMergedRollback(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	// A rollback window lets legacy DSPO client-side-merge over the
	// platform-created webhook RBAC: the manifestival marker is stripped and
	// the owner reference points at the DSPO manager Deployment. The platform
	// must fail loudly instead of silently adopting or serving from it.
	manager := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: dspoServiceAccount, Namespace: applicationsNamespace, UID: "manager-uid",
	}}
	owner := metav1.NewControllerRef(manager, appsv1.SchemeGroupVersion.WithKind("Deployment"))
	backend := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: sharedWebhookName, Namespace: manager.Namespace,
		OwnerReferences: []metav1.OwnerReference{*owner},
	}}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name: sharedWebhookName, Namespace: manager.Namespace,
		OwnerReferences: []metav1.OwnerReference{*owner},
	}}
	// The polluted shape: legacy owner reference on cluster-scoped objects,
	// no "manifestival: new" marker.
	clusterMeta := metav1.ObjectMeta{
		Name: sharedWebhookName, OwnerReferences: []metav1.OwnerReference{*owner},
	}
	pollutedRole := &rbacv1.ClusterRole{ObjectMeta: clusterMeta}
	pollutedBinding := &rbacv1.ClusterRoleBinding{ObjectMeta: clusterMeta}

	dspa := grantTestDSPA("project", "native")
	dspa.SetUID("native-dspa")
	dspa.SetFinalizers([]string{dspoDSPAFinalizer})
	g.Expect(unstructured.SetNestedField(dspa.Object, "kubernetes", "spec", "apiServer", "pipelineStore")).To(Succeed())
	server := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: dspa.GetNamespace(), Name: "ds-pipeline-native",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dspa, dspaGVK)},
		},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "ds-pipeline-api-server", Args: []string{"--pipelinesStoreKubernetes=true"}}},
		}}},
	}
	rr := dspaGrantRequest(t, manager, backend, account, pollutedRole, pollutedBinding, server)

	err := reconcilePlatformWebhook(ctx, rr, rr.Client, manager)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("owned outside the data science pipelines component"))
	// The polluted objects must be left untouched, not adopted.
	current := &rbacv1.ClusterRole{}
	g.Expect(rr.Client.Get(ctx, client.ObjectKey{Name: sharedWebhookName}, current)).To(Succeed())
	g.Expect(current.OwnerReferences).To(HaveLen(1))
	g.Expect(string(current.OwnerReferences[0].UID)).To(Equal("manager-uid"))
}

func TestWebhookProvisioningWaitsForTheSharedWebhookServiceAccount(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	rr := dspaGrantRequest(t)

	// Component-lifecycle admission: with no backend deployed yet, the
	// reconcile surfaces a wait error instead of provisioning anything, and
	// revokes nothing that does not exist.
	operator := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: dspoServiceAccount, Namespace: rr.DSCI.Spec.ApplicationsNamespace, UID: "manager-uid"}}
	g.Expect(reconcilePlatformWebhook(ctx, rr, rr.Client, operator)).
		To(MatchError(ContainSubstring("waiting for the shared webhook ServiceAccount")))
	key := client.ObjectKey{Name: sharedWebhookName}
	g.Expect(k8serr.IsNotFound(rr.Client.Get(ctx, key, &rbacv1.ClusterRoleBinding{}))).To(BeTrue())
	g.Expect(k8serr.IsNotFound(rr.Client.Get(ctx, client.ObjectKey{Name: pipelineVersionWebhookName}, &admissionregistrationv1.MutatingWebhookConfiguration{}))).To(BeTrue())
}

func TestWebhookRegistrationWaitsForEndpointAndCA(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, quiesce := startDSPAGrantTestController(t, nil)
	namespace := applicationsNamespace
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	rr := &types.ReconciliationRequest{Client: api, Instance: instance}
	deployment := createScopedManagerForEnvtest(t, api, namespace)
	// The test drives reconcilePlatformWebhook by hand; stop the live
	// controller so its reconciles cannot race the assertions.
	quiesce()
	key := client.ObjectKey{Name: pipelineVersionWebhookName}
	mutating := &admissionregistrationv1.MutatingWebhookConfiguration{}
	validating := &admissionregistrationv1.ValidatingWebhookConfiguration{}

	g.Expect(reconcilePlatformWebhook(ctx, rr, api, deployment)).
		To(MatchError(ContainSubstring("waiting for the shared webhook ServiceAccount")))
	bindingKey := client.ObjectKey{Name: sharedWebhookName}
	g.Expect(api.Get(ctx, bindingKey, &rbacv1.ClusterRoleBinding{})).To(Satisfy(k8serr.IsNotFound))

	createSharedWebhookAccountForEnvtest(t, api, deployment)
	g.Expect(reconcilePlatformWebhook(ctx, rr, api, deployment)).
		To(MatchError(ContainSubstring("waiting for the shared webhook Deployment")))
	g.Expect(k8serr.IsNotFound(api.Get(ctx, bindingKey, &rbacv1.ClusterRoleBinding{}))).To(BeTrue())
	g.Expect(k8serr.IsNotFound(api.Get(ctx, key, mutating))).To(BeTrue())
	g.Expect(k8serr.IsNotFound(api.Get(ctx, key, validating))).To(BeTrue())

	backend := createReadyWebhookDeployment(t, api, deployment)
	publishWebhookEndpoint(t, api, backend)
	g.Expect(reconcilePlatformWebhook(ctx, rr, api, deployment)).
		To(MatchError(ContainSubstring("waiting for the shared webhook CA bundle")))
	g.Expect(k8serr.IsNotFound(api.Get(ctx, key, mutating))).To(BeTrue())
	g.Expect(k8serr.IsNotFound(api.Get(ctx, key, validating))).To(BeTrue())

	bundle, _, err := cert.GenerateSelfSignedCertKey("localhost", nil, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(api.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: sharedWebhookCAConfigMap},
		Data:       map[string]string{sharedWebhookCAKey: string(bundle)},
	})).To(Succeed())
	service := &corev1.Service{}
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(backend), service)).To(Succeed())
	service.OwnerReferences = nil
	g.Expect(api.Update(ctx, service)).To(Succeed())
	g.Expect(reconcilePlatformWebhook(ctx, rr, api, deployment)).
		To(MatchError(ContainSubstring("waiting for the shared webhook CA bundle")))
	g.Expect(api.Get(ctx, key, mutating)).To(Satisfy(k8serr.IsNotFound))
	g.Expect(api.Get(ctx, key, validating)).To(Satisfy(k8serr.IsNotFound))

	service.OwnerReferences = backend.OwnerReferences
	g.Expect(api.Update(ctx, service)).To(Succeed())
	g.Expect(reconcilePlatformWebhook(ctx, rr, api, deployment)).To(Succeed())
	g.Expect(reconcilePlatformWebhook(ctx, rr, api, deployment)).To(Succeed())
	g.Expect(api.Get(ctx, key, mutating)).To(Succeed())
	g.Expect(api.Get(ctx, key, validating)).To(Succeed())
	g.Expect(mutating.Webhooks[0].ClientConfig.CABundle).To(Equal(bundle))
	g.Expect(validating.Webhooks[0].ClientConfig.CABundle).To(Equal(bundle))
}

func TestWebhookAdmissionIsRevokedWhenTheBackendDisappears(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, quiesce := startDSPAGrantTestController(t, nil)
	const namespace = applicationsNamespace
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	rr := &types.ReconciliationRequest{Client: api, Instance: instance}
	manager := createScopedManagerForEnvtest(t, api, namespace)
	// The test drives reconcilePlatformWebhook by hand; stop the live
	// controller so its reconciles cannot race the assertions.
	quiesce()
	backend := createReadyWebhookDeployment(t, api, manager)
	publishWebhookEndpoint(t, api, backend)
	createSharedWebhookAccountForEnvtest(t, api, manager)
	bundle, _, err := cert.GenerateSelfSignedCertKey("localhost", nil, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(api.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: sharedWebhookCAConfigMap},
		Data:       map[string]string{sharedWebhookCAKey: string(bundle)},
	})).To(Succeed())
	g.Expect(reconcilePlatformWebhook(ctx, rr, api, manager)).To(Succeed())
	key := client.ObjectKey{Name: pipelineVersionWebhookName}
	rbacKey := client.ObjectKey{Name: sharedWebhookName}
	grant := &rbacv1.ClusterRoleBinding{}
	g.Expect(api.Get(ctx, rbacKey, grant)).To(Succeed())

	g.Expect(api.Delete(ctx, backend)).To(Succeed())
	g.Eventually(func(g Gomega) {
		err := reconcilePlatformWebhook(ctx, rr, api, manager)
		g.Expect(err).To(MatchError(ContainSubstring("waiting for the shared webhook Deployment")))
		g.Expect(k8serr.IsNotFound(api.Get(ctx, key, &admissionregistrationv1.MutatingWebhookConfiguration{}))).To(BeTrue())
		g.Expect(k8serr.IsNotFound(api.Get(ctx, key, &admissionregistrationv1.ValidatingWebhookConfiguration{}))).To(BeTrue())
		g.Expect(k8serr.IsNotFound(api.Get(ctx, rbacKey, grant))).To(BeTrue())
	}).Should(Succeed())
}

func TestWebhookAdmissionIsRevokedWithInvalidAnnotationsAndNoBackend(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, quiesce := startDSPAGrantTestController(t, nil)
	const namespace = applicationsNamespace
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	rr := &types.ReconciliationRequest{Client: api, Instance: instance}
	manager := createScopedManagerForEnvtest(t, api, namespace)
	// The test drives reconcilePlatformWebhook by hand; stop the live
	// controller so its reconciles cannot race the assertions.
	quiesce()
	backend := createReadyWebhookDeployment(t, api, manager)
	publishWebhookEndpoint(t, api, backend)
	createSharedWebhookAccountForEnvtest(t, api, manager)
	bundle, _, err := cert.GenerateSelfSignedCertKey("localhost", nil, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(api.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: sharedWebhookCAConfigMap},
		Data:       map[string]string{sharedWebhookCAKey: string(bundle)},
	})).To(Succeed())
	g.Expect(reconcilePlatformWebhook(ctx, rr, api, manager)).To(Succeed())
	key := client.ObjectKey{Name: pipelineVersionWebhookName}
	rbacKey := client.ObjectKey{Name: sharedWebhookName}

	// Invalid annotations with the backend still present: provisioning
	// reports the decode error.
	manager.Spec.Template.Spec.Containers[0].Env = append(
		manager.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: "WEBHOOK_ANNOTATIONS", Value: "{invalid"})
	g.Expect(api.Update(ctx, manager)).To(Succeed())
	g.Expect(reconcilePlatformWebhook(ctx, rr, api, manager)).
		To(MatchError(ContainSubstring("decode platform webhook annotations")))

	// Invalid annotations plus a removed backend: revocation must still win
	// over the decode error.
	g.Expect(api.Delete(ctx, backend)).To(Succeed())
	g.Eventually(func(g Gomega) {
		err := reconcilePlatformWebhook(ctx, rr, api, manager)
		g.Expect(err).To(MatchError(ContainSubstring("waiting for the shared webhook Deployment")))
		g.Expect(k8serr.IsNotFound(api.Get(ctx, key, &admissionregistrationv1.MutatingWebhookConfiguration{}))).To(BeTrue())
		g.Expect(k8serr.IsNotFound(api.Get(ctx, key, &admissionregistrationv1.ValidatingWebhookConfiguration{}))).To(BeTrue())
		g.Expect(k8serr.IsNotFound(api.Get(ctx, rbacKey, &rbacv1.ClusterRoleBinding{}))).To(BeTrue())
	}).Should(Succeed())
}

func TestPlatformWebhookGrantsOnlyToAnOwnedServiceAccount(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	const namespace = applicationsNamespace
	operator := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: dspoServiceAccount, Namespace: namespace, UID: "operator-uid"}}
	key := client.ObjectKey{Namespace: namespace, Name: sharedWebhookName}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "foreign-account"}}
	rr := dspaGrantRequest(t, operator, account)
	reconcile := func() error { return reconcilePlatformWebhook(ctx, rr, rr.Client, operator) }
	binding := &rbacv1.ClusterRoleBinding{}
	bindingKey := client.ObjectKey{Name: sharedWebhookName}

	g.Expect(reconcile()).To(MatchError(ContainSubstring("waiting for the shared webhook ServiceAccount")))
	g.Expect(rr.Client.Get(ctx, bindingKey, binding)).To(Satisfy(k8serr.IsNotFound))
	g.Expect(rr.Client.Get(ctx, key, account)).To(Succeed())
	g.Expect(account.OwnerReferences).To(BeEmpty())

	g.Expect(rr.Client.Delete(ctx, account)).To(Succeed())
	owned := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Namespace: key.Namespace, Name: key.Name, UID: "owned-account",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(operator, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
	}}
	g.Expect(rr.Client.Create(ctx, owned)).To(Succeed())
	// Without a backend the registrations and grant are revoked while the
	// component waits for the Deployment to return.
	g.Expect(reconcile()).To(MatchError(ContainSubstring("waiting for the shared webhook Deployment")))
	g.Expect(k8serr.IsNotFound(rr.Client.Get(ctx, bindingKey, binding))).To(BeTrue())

	g.Expect(rr.Client.Delete(ctx, owned)).To(Succeed())
	replacement := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "foreign-replacement"}}
	g.Expect(rr.Client.Create(ctx, replacement)).To(Succeed())
	// A foreign account revokes the grant and keeps retrying.
	g.Expect(reconcile()).To(MatchError(ContainSubstring("waiting for the shared webhook ServiceAccount")))
	g.Expect(rr.Client.Get(ctx, bindingKey, binding)).To(Satisfy(k8serr.IsNotFound))
	g.Expect(rr.Client.Get(ctx, key, replacement)).To(Succeed())
	g.Expect(replacement.OwnerReferences).To(BeEmpty())
}

func TestWebhookRBACSurvivesWhileRegistrationIsTerminating(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, _ := startDSPAGrantTestController(t, nil)
	const applications = applicationsNamespace
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: applications}})).To(Succeed())
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	manager := createScopedManagerForEnvtest(t, api, applications)
	rr := &types.ReconciliationRequest{Client: api, Instance: instance}
	// A foreign webhook ServiceAccount forces the revoke path, where a
	// terminating registration is a visible wait instead of a silent skip.
	foreign := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Namespace: applications, Name: sharedWebhookName, UID: "foreign-account",
	}}
	g.Expect(api.Create(ctx, foreign)).To(Succeed())
	rbac, registrations := platformWebhookResources(applications, nil)
	for _, object := range append(rbac, registrations...) {
		g.Expect(ctrl.SetControllerReference(instance, object, api.Scheme())).To(Succeed())
		if _, ok := object.(*admissionregistrationv1.ValidatingWebhookConfiguration); ok {
			object.SetFinalizers([]string{"test.example/hold-registration"})
		}
		g.Expect(api.Create(ctx, object)).To(Succeed())
	}
	validating, _ := registrations[1].(*admissionregistrationv1.ValidatingWebhookConfiguration)
	g.Expect(validating).NotTo(BeNil())
	g.Expect(api.Delete(ctx, validating)).To(Succeed())

	key := client.ObjectKey{Name: pipelineVersionWebhookName}
	rbacKey := client.ObjectKey{Name: sharedWebhookName}

	// The mutating registration is revoked immediately, but the terminating
	// validating one blocks the rest of the revocation with a wait error
	// while RBAC survives the graceful deletion.
	g.Expect(reconcilePlatformWebhook(ctx, rr, api, manager)).
		To(MatchError(ContainSubstring("waiting for the shared webhook admission")))
	g.Expect(k8serr.IsNotFound(api.Get(ctx, key, &admissionregistrationv1.MutatingWebhookConfiguration{}))).To(BeTrue())
	g.Expect(api.Get(ctx, key, validating)).To(Succeed())
	g.Expect(validating.DeletionTimestamp.IsZero()).To(BeFalse())
	// The grant binding is revoked upfront for the foreign account; the
	// ClusterRole survives until the registration revocation completes.
	g.Expect(k8serr.IsNotFound(api.Get(ctx, rbacKey, &rbacv1.ClusterRoleBinding{}))).To(BeTrue())
	g.Expect(api.Get(ctx, rbacKey, &rbacv1.ClusterRole{})).To(Succeed())

	validating.Finalizers = nil
	g.Expect(api.Update(ctx, validating)).To(Succeed())
	// Once the registration is gone the revocation completes; the SA wait
	// keeps the component retrying until a usable account appears.
	g.Expect(reconcilePlatformWebhook(ctx, rr, api, manager)).
		To(MatchError(ContainSubstring("waiting for the shared webhook ServiceAccount")))
	g.Expect(k8serr.IsNotFound(api.Get(ctx, rbacKey, &rbacv1.ClusterRoleBinding{}))).To(BeTrue())
	g.Expect(k8serr.IsNotFound(api.Get(ctx, rbacKey, &rbacv1.ClusterRole{}))).To(BeTrue())
}
func TestWebhookAdmissionIsRevokedWithoutAUsableServiceAccount(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, _ := startDSPAGrantTestController(t, nil)
	namespace := applicationsNamespace
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	rr := &types.ReconciliationRequest{Client: api, Instance: instance}
	operator := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: dspoServiceAccount, UID: "manager-uid"}}
	rbac, registrations := platformWebhookResources(namespace, nil)
	for _, object := range append(rbac, registrations...) {
		g.Expect(ctrl.SetControllerReference(instance, object, api.Scheme())).To(Succeed())
		g.Expect(api.Create(ctx, object)).To(Succeed())
	}

	key := client.ObjectKey{Name: pipelineVersionWebhookName}
	rbacKey := client.ObjectKey{Name: sharedWebhookName}

	// No shared-webhook ServiceAccount exists: failurePolicy: Fail admission
	// must not stay live against a backend that does not exist, so the
	// reconcile revokes it and keeps retrying visibly.
	g.Expect(reconcilePlatformWebhook(ctx, rr, api, operator)).
		To(MatchError(ContainSubstring("waiting for the shared webhook ServiceAccount")))
	g.Expect(k8serr.IsNotFound(api.Get(ctx, key, &admissionregistrationv1.MutatingWebhookConfiguration{}))).To(BeTrue())
	g.Expect(k8serr.IsNotFound(api.Get(ctx, key, &admissionregistrationv1.ValidatingWebhookConfiguration{}))).To(BeTrue())
	g.Expect(k8serr.IsNotFound(api.Get(ctx, rbacKey, &rbacv1.ClusterRoleBinding{}))).To(BeTrue())
	g.Expect(k8serr.IsNotFound(api.Get(ctx, rbacKey, &rbacv1.ClusterRole{}))).To(BeTrue())
}

func TestSharedWebhookUsesApplicationsNamespaceAndPlatformAnnotations(t *testing.T) {
	g := NewWithT(t)
	// A custom annotation cannot freeze the injected CA bundle: the platform
	// deletes the protected key from the custom annotations before merging.
	rbac, registrations := platformWebhookResources("custom-applications", map[string]string{
		"custom.example/label":                      "value",
		"service.beta.openshift.io/inject-cabundle": "false",
	})
	g.Expect(rbac).To(HaveLen(2))
	g.Expect(registrations).To(HaveLen(2))

	binding, ok := rbac[1].(*rbacv1.ClusterRoleBinding)
	g.Expect(ok).To(BeTrue())
	g.Expect(binding.Subjects).To(Equal([]rbacv1.Subject{{
		Kind: rbacv1.ServiceAccountKind, Namespace: "custom-applications", Name: "ds-pipelines-webhook",
	}}))

	mutating, ok := registrations[0].(*admissionregistrationv1.MutatingWebhookConfiguration)
	g.Expect(ok).To(BeTrue())
	validating, ok := registrations[1].(*admissionregistrationv1.ValidatingWebhookConfiguration)
	g.Expect(ok).To(BeTrue())
	g.Expect(mutating.Webhooks[0].ClientConfig.Service.Namespace).To(Equal("custom-applications"))
	g.Expect(validating.Webhooks[0].ClientConfig.Service.Namespace).To(Equal("custom-applications"))

	for _, webhook := range []client.Object{mutating, validating} {
		g.Expect(webhook.GetAnnotations()).To(HaveKeyWithValue("service.beta.openshift.io/inject-cabundle", "true"))
		g.Expect(webhook.GetAnnotations()).To(HaveKeyWithValue("custom.example/label", "value"))
	}
}

func TestScopedRolloutWaitsForOldDSPOReplicas(t *testing.T) {
	g := NewWithT(t)
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "manager", Env: []corev1.EnvVar{{Name: "DSPO_PLATFORM_MANAGED_RBAC", Value: "true"}},
			}}}},
		},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1},
	}
	g.Expect(scopedDSPORolloutComplete(deployment)).To(BeFalse())
	deployment.Status.ObservedGeneration = 2
	g.Expect(scopedDSPORolloutComplete(deployment)).To(BeFalse())
	deployment.Status.Replicas = 1
	g.Expect(scopedDSPORolloutComplete(deployment)).To(BeTrue())
	deployment.Spec.Template.Spec.Containers[0].Env = nil
	g.Expect(scopedDSPORolloutComplete(deployment)).To(BeFalse())
}

func TestScopedDSPORolloutCompleteRejectsZeroAndPartialRollouts(t *testing.T) {
	g := NewWithT(t)
	ready := func() *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Spec: appsv1.DeploymentSpec{
				Replicas: new(int32(1)),
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "manager", Env: []corev1.EnvVar{{Name: "DSPO_PLATFORM_MANAGED_RBAC", Value: "true"}},
				}}}},
			},
			Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1},
		}
	}

	zero := ready()
	zero.Spec.Replicas = new(int32(0))
	g.Expect(scopedDSPORolloutComplete(zero)).To(BeFalse(), "zero replicas never complete the rollout")

	nilReplicas := ready()
	nilReplicas.Spec.Replicas = nil
	g.Expect(scopedDSPORolloutComplete(nilReplicas)).To(BeFalse(), "a nil replica count never completes the rollout")

	for name, mutate := range map[string]func(*appsv1.Deployment){
		"available below desired":   func(d *appsv1.Deployment) { d.Status.AvailableReplicas = 0 },
		"updated below desired":     func(d *appsv1.Deployment) { d.Status.UpdatedReplicas = 0 },
		"observed generation stale": func(d *appsv1.Deployment) { d.Status.ObservedGeneration = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			d := ready()
			mutate(d)
			g.Expect(scopedDSPORolloutComplete(d)).To(BeFalse())
		})
	}
}

func TestLegacyGrantsRemovedOnlyAfterScopedRollout(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, quiesce := startDSPAGrantTestController(t, nil)
	const applications = applicationsNamespace
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: applications}})).To(Succeed())
	installDSPATestCRD(t, api)
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	rr := &types.ReconciliationRequest{
		Client: api, Instance: instance, Manifests: []types.ManifestInfo{{SourcePath: scopedRHOAIOverlay}},
		DSCI: &dsciv1.DSCInitialization{Spec: dsciv1.DSCInitializationSpec{ApplicationsNamespace: applications}},
	}
	addRenderedDSPO(t, rr, true)
	// The test drives completeScopedDSPORollout by hand; stop the live
	// controller so its reconciles cannot race the assertions.
	quiesce()
	// Manager present but not fully rolled out yet.
	labels := map[string]string{"app": "scoped-dspo"}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: dspoServiceAccount, Namespace: applications},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "manager", Image: "example.invalid/test", Env: []corev1.EnvVar{{Name: "DSPO_PLATFORM_MANAGED_RBAC", Value: "true"}},
				}}, ServiceAccountName: dspoServiceAccount},
			},
		},
	}
	g.Expect(api.Create(ctx, deployment)).To(Succeed())

	bindingKeys := make([]client.ObjectKey, 0, 2)
	for _, role := range []string{LegacyComponentName + "-manager-role", LegacyComponentName + "-manager-argo-role"} {
		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: role + "binding"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: role},
		}
		g.Expect(ctrl.SetControllerReference(instance, binding, api.Scheme())).To(Succeed())
		g.Expect(api.Create(ctx, binding)).To(Succeed())
		bindingKeys = append(bindingKeys, client.ObjectKeyFromObject(binding))
	}

	g.Expect(completeScopedDSPORollout(ctx, rr, api, true)).To(Succeed())
	for _, key := range bindingKeys {
		g.Expect(api.Get(ctx, key, &rbacv1.ClusterRoleBinding{})).To(Succeed())
	}

	// Rolled out but the runtime is not confirmed yet: still no retirement.
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	g.Expect(api.Status().Update(ctx, deployment)).To(Succeed())
	createReadyWebhookEndpoint(t, api, deployment)
	g.Expect(completeScopedDSPORollout(ctx, rr, api, true)).To(Succeed())
	for _, key := range bindingKeys {
		g.Expect(api.Get(ctx, key, &rbacv1.ClusterRoleBinding{})).To(Succeed())
	}

	reportScopedDSPORuntime(t, api, deployment)

	g.Expect(completeScopedDSPORollout(ctx, rr, api, true)).To(Succeed())
	for _, key := range bindingKeys {
		g.Expect(k8serr.IsNotFound(api.Get(ctx, key, &rbacv1.ClusterRoleBinding{}))).To(BeTrue())
	}

	// A rollback window lets legacy DSPO recreate the broad bindings. The
	// rollout gate must retire them again on every pass once scoped returns.
	for _, role := range []string{LegacyComponentName + "-manager-role", LegacyComponentName + "-manager-argo-role"} {
		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: role + "binding"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: role},
		}
		g.Expect(ctrl.SetControllerReference(instance, binding, api.Scheme())).To(Succeed())
		g.Expect(api.Create(ctx, binding)).To(Succeed())
	}

	g.Expect(completeScopedDSPORollout(ctx, rr, api, true)).To(Succeed())
	for _, key := range bindingKeys {
		g.Expect(k8serr.IsNotFound(api.Get(ctx, key, &rbacv1.ClusterRoleBinding{}))).To(BeTrue(),
			"legacy bindings recreated during a rollback window must be retired again")
	}
}
func TestWebhookCleanupContinuesWhenProjectGrantFails(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, quiesce := startDSPAGrantTestController(t, nil)
	const applications = applicationsNamespace
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: applications}})).To(Succeed())
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: firstGrantProject}})).To(Succeed())
	installDSPATestCRD(t, api)
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	manager := createScopedManagerForEnvtest(t, api, applications)
	createReadyWebhookEndpoint(t, api, manager)
	blocked := &rejectRoleBindingCreate{Client: api}
	rr := &types.ReconciliationRequest{
		Client: blocked, Instance: instance, Manifests: []types.ManifestInfo{{SourcePath: scopedRHOAIOverlay}},
		DSCI: &dsciv1.DSCInitialization{Spec: dsciv1.DSCInitializationSpec{ApplicationsNamespace: applications}},
	}
	addRenderedDSPO(t, rr, true)
	g.Expect(api.Create(ctx, grantTestDSPA(firstGrantProject, "sample"))).To(Succeed())
	reportScopedDSPORuntime(t, blocked, manager)
	quiesce()
	legacy := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: LegacyComponentName + "-manager-rolebinding"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: LegacyComponentName + "-manager-role"},
	}
	g.Expect(ctrl.SetControllerReference(instance, legacy, api.Scheme())).To(Succeed())
	g.Expect(api.Create(ctx, legacy)).To(Succeed())

	// Grant reconciliation fails for the project, but the component-lifecycle
	// admission still converges; only the legacy retirement stays blocked.
	g.Expect(reconcileDSPAPermissions(blocked)(ctx, rr)).To(MatchError(ContainSubstring(firstGrantProject)))

	key := client.ObjectKey{Name: pipelineVersionWebhookName}
	g.Expect(api.Get(ctx, key, &admissionregistrationv1.MutatingWebhookConfiguration{})).To(Succeed())
	g.Expect(api.Get(ctx, key, &admissionregistrationv1.ValidatingWebhookConfiguration{})).To(Succeed())
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed(),
		"grants not ready must keep the legacy binding retired gate closed")
}
func reportScopedDSPORuntime(t *testing.T, api client.Client, deployment *appsv1.Deployment) {
	t.Helper()
	g := NewWithT(t)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "scoped-dspo", Namespace: deployment.Namespace, UID: "scoped-pod-uid",
			Labels: deployment.Spec.Selector.MatchLabels,
		},
		Spec: corev1.PodSpec{Containers: deployment.Spec.Template.Spec.Containers, ServiceAccountName: dspoServiceAccount},
	}
	g.Expect(api.Create(t.Context(), pod)).To(Succeed())
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	g.Expect(api.Status().Update(t.Context(), pod)).To(Succeed())
	g.Expect(api.Create(t.Context(), &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "data-science-pipelines-operator-scoped-rbac", Namespace: deployment.Namespace},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: new(pod.Name + "/" + string(pod.UID))},
	})).To(Succeed())
}

type deleteAfterWebhookRead struct {
	client.Client
	key     client.ObjectKey
	deleted bool
}

func (r *deleteAfterWebhookRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Client.Get(ctx, key, obj, opts...)
	if err == nil && key == r.key && !r.deleted {
		err = r.Delete(ctx, obj)
		r.deleted = err == nil
	}
	return err
}

func TestWebhookUpdateDoesNotRecreateDeletedRegistration(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, _ := startDSPAGrantTestController(t, nil)
	const namespace = applicationsNamespace
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	_, registrations := platformWebhookResources(namespace, nil)
	desired := registrations[1]
	existing, _ := desired.DeepCopyObject().(client.Object)
	g.Expect(existing).NotTo(BeNil())
	g.Expect(ctrl.SetControllerReference(instance, existing, api.Scheme())).To(Succeed())
	g.Expect(api.Create(ctx, existing)).To(Succeed())
	reader := &deleteAfterWebhookRead{Client: api, key: client.ObjectKeyFromObject(existing)}
	operator := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: namespace}}
	rr := &types.ReconciliationRequest{Client: api, Instance: instance}

	// The registration disappears after the ownership read. No backend is ready to replace it.
	g.Expect(reconcilePlatformWebhookResource(ctx, rr, reader, operator, desired, true)).To(Satisfy(k8serr.IsConflict))
	g.Expect(reader.deleted).To(BeTrue())
	g.Expect(api.Get(ctx, reader.key, existing)).To(Satisfy(k8serr.IsNotFound))
	// No ready backend means no CA bundle: the resource stays deleted and the
	// component keeps retrying instead of recreating silently.
	g.Expect(reconcilePlatformWebhookResource(ctx, rr, api, operator, desired, true)).
		To(MatchError(ContainSubstring("waiting for the shared webhook CA bundle")))
	g.Expect(api.Get(ctx, reader.key, existing)).To(Satisfy(k8serr.IsNotFound))
}

func TestRenderedDSPODeterminesScopedMode(t *testing.T) {
	g := NewWithT(t)
	rr := dspaGrantRequest(t)
	rr.Manifests = []types.ManifestInfo{{SourcePath: "overlays/rhoai-scoped/"}}
	addRenderedDSPO(t, rr, true)
	scoped, err := scopedDSPAManifests(rr)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(scoped).To(BeTrue())

	rr.Manifests[0].SourcePath = "overlays/site"
	scoped, err = scopedDSPAManifests(rr)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(scoped).To(BeTrue())

	addRenderedDSPO(t, rr, false)
	scoped, err = scopedDSPAManifests(rr)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(scoped).To(BeFalse())
}

func addRenderedDSPO(t *testing.T, rr *types.ReconciliationRequest, scoped bool) {
	t.Helper()
	g := NewWithT(t)
	mode := "false"
	if scoped {
		mode = "true"
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: dspoServiceAccount, Namespace: rr.DSCI.Spec.ApplicationsNamespace},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "manager", Env: []corev1.EnvVar{{Name: "DSPO_PLATFORM_MANAGED_RBAC", Value: mode}}}},
		}}},
	}
	rr.Resources = nil
	g.Expect(rr.AddResources(deployment)).To(Succeed())
}

func TestPlatformWebhookAdoptionPreservesInjectedCABundle(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, _ := startDSPAGrantTestController(t, nil)
	componentKey := createDSPAGrantTestComponent(t, api)
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, componentKey, instance)).To(Succeed())
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: dspoServiceAccount, UID: "legacy-dspo"}}
	rr := &types.ReconciliationRequest{Client: api, Instance: instance}

	_, registrations := platformWebhookResources(applicationsNamespace, nil)
	desired, ok := registrations[1].(*admissionregistrationv1.ValidatingWebhookConfiguration)
	g.Expect(ok).To(BeTrue())
	legacy := desired.DeepCopy()
	legacy.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "apps/v1", Kind: "Deployment", Name: deployment.Name, UID: deployment.UID, Controller: new(true),
	}}
	legacy.Annotations[manifestivalAnnotation] = manifestivalMarker
	legacy.Annotations["example.test/external"] = "preserve"
	desired.Annotations["example.test/managed"] = "platform"
	caBundle, _, err := cert.GenerateSelfSignedCertKey("localhost", nil, nil)
	g.Expect(err).NotTo(HaveOccurred())
	legacy.Webhooks[0].ClientConfig.CABundle = caBundle
	g.Expect(api.Create(ctx, legacy)).To(Succeed())

	g.Expect(reconcilePlatformWebhookResource(ctx, rr, api, deployment, desired, true)).To(Succeed())
	current := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	key := client.ObjectKeyFromObject(legacy)
	g.Expect(api.Get(ctx, key, current)).To(Succeed())
	g.Expect(metav1.IsControlledBy(current, instance)).To(BeTrue())
	g.Expect(current.Webhooks[0].ClientConfig.CABundle).To(Equal(caBundle))
	g.Expect(current.Annotations).To(HaveKeyWithValue("example.test/managed", "platform"))

	delete(desired.Annotations, "example.test/managed")
	g.Expect(reconcilePlatformWebhookResource(ctx, rr, api, deployment, desired, true)).To(Succeed())
	current = &admissionregistrationv1.ValidatingWebhookConfiguration{}
	g.Expect(api.Get(ctx, key, current)).To(Succeed())
	g.Expect(current.Annotations).To(HaveKeyWithValue("example.test/external", "preserve"))
	g.Expect(current.Annotations).NotTo(HaveKey("example.test/managed"))
	g.Expect(current.Webhooks[0].ClientConfig.CABundle).To(Equal(caBundle))

	g.Expect(reconcilePlatformWebhookResource(ctx, rr, api, deployment, desired, false)).To(Succeed())
	g.Expect(k8serr.IsNotFound(api.Get(ctx, key, current))).To(BeTrue())
}
