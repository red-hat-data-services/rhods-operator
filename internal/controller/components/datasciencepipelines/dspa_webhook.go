package datasciencepipelines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	componentApi "github.com/opendatahub-io/opendatahub-operator/v2/api/components/v1alpha1"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster/gvk"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/resources"
)

const (
	sharedWebhookName          = "ds-pipelines-webhook"
	sharedWebhookCAConfigMap   = "openshift-service-ca.crt"
	sharedWebhookCAKey         = "service-ca.crt"
	sharedWebhookPort          = int32(8443)
	pipelineVersionWebhookName = "pipelineversions.pipelines.kubeflow.org"
	webhookFieldOwner          = "datasciencepipelines-webhook"
	webhookBootstrapFieldOwner = "datasciencepipelines-webhook-bootstrap"
)

func isPlatformWebhookOwner(owner metav1.OwnerReference, instance metav1.Object) bool {
	return owner.UID != "" && owner.UID == instance.GetUID() && owner.Name == instance.GetName() &&
		owner.APIVersion == componentApi.GroupVersion.String() && owner.Kind == componentApi.DataSciencePipelinesKind
}

func platformWebhookResources(namespace string, customAnnotations map[string]string) ([]client.Object, []client.Object) {
	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: sharedWebhookName},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"pipelines.kubeflow.org"}, Resources: []string{"pipelines"}, Verbs: []string{"get", "list", "watch"},
		}},
	}
	objectMeta := metav1.ObjectMeta{
		Name:        pipelineVersionWebhookName,
		Annotations: map[string]string{"service.beta.openshift.io/inject-cabundle": "true"},
	}
	// The injected CA bundle keeps the registrations valid across service CA
	// rotation; never let a custom annotation freeze it at the seed value.
	delete(customAnnotations, "service.beta.openshift.io/inject-cabundle")
	maps.Copy(objectMeta.Annotations, customAnnotations)

	failurePolicy := admissionregistrationv1.Fail
	sideEffects := admissionregistrationv1.SideEffectClassNone
	scope := admissionregistrationv1.NamespacedScope
	rules := []admissionregistrationv1.RuleWithOperations{{
		Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
		Rule: admissionregistrationv1.Rule{
			APIGroups: []string{"pipelines.kubeflow.org"}, APIVersions: []string{"v2beta1"},
			Resources: []string{"pipelineversions"}, Scope: &scope,
		},
	}}
	webhookConfig := func(path string) admissionregistrationv1.WebhookClientConfig {
		return admissionregistrationv1.WebhookClientConfig{Service: &admissionregistrationv1.ServiceReference{
			Name: sharedWebhookName, Namespace: namespace, Path: &path, Port: new(sharedWebhookPort),
		}}
	}
	mutating := &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: *objectMeta.DeepCopy(),
		Webhooks: []admissionregistrationv1.MutatingWebhook{{
			Name: pipelineVersionWebhookName, ClientConfig: webhookConfig("/webhooks/mutate-pipelineversion"),
			Rules: rules, FailurePolicy: &failurePolicy, SideEffects: &sideEffects, AdmissionReviewVersions: []string{"v1"},
		}},
	}
	validating := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: *objectMeta.DeepCopy(),
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name: pipelineVersionWebhookName, ClientConfig: webhookConfig("/webhooks/validate-pipelineversion"),
			Rules: rules, FailurePolicy: &failurePolicy, SideEffects: &sideEffects, AdmissionReviewVersions: []string{"v1"},
		}},
	}

	return []client.Object{role, platformWebhookBinding(namespace)}, []client.Object{mutating, validating}
}

func platformWebhookBinding(namespace string) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: sharedWebhookName},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: sharedWebhookName},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: sharedWebhookName, Namespace: namespace}},
	}
}

func reconcilePlatformWebhook(
	ctx context.Context, rr *types.ReconciliationRequest, reader client.Reader,
	deployment *appsv1.Deployment,
) error {
	account, err := sharedWebhookServiceAccount(ctx, reader, deployment.Namespace)
	if err != nil {
		return err
	}
	ownedAccount := account != nil && isScopedWebhookOwnedBy(account, deployment)
	if account != nil && !ownedAccount {
		// The binding refers to a ServiceAccount by name. Remove our binding
		// if a different account has taken that name.
		binding := platformWebhookBinding(deployment.Namespace)
		if err := reconcilePlatformWebhookResource(ctx, rr, reader, deployment, binding, false); err != nil {
			return fmt.Errorf("revoke shared webhook grant for an unrelated ServiceAccount: %w", err)
		}
	}

	backend, err := sharedWebhookDeployment(ctx, reader, deployment.Namespace)
	if err != nil {
		return err
	}
	foreignBackend := backend != nil && !isScopedWebhookOwnedBy(backend, deployment)

	usableAccount := ownedAccount && account.DeletionTimestamp.IsZero()
	if !usableAccount || foreignBackend {
		// A foreign, deleting, or absent ServiceAccount — or a backend the
		// platform does not own — must not keep its grants: remove the
		// admission registrations and RBAC while retrying, so failurePolicy:
		// Fail admission cannot stay live against a backend that does not
		// serve the platform's identity.
		rbac, registrations := platformWebhookResources(deployment.Namespace, nil)
		if err := revokeAdmission(ctx, reader, rr, deployment, registrations, rbac); err != nil {
			return err
		}
		if foreignBackend {
			return fmt.Errorf("shared webhook Deployment %s is not controlled by DSPO", client.ObjectKeyFromObject(backend))
		}
		// No usable account must not report healthy: keep the component
		// retrying so the missing state stays visible.
		return fmt.Errorf("waiting for the shared webhook ServiceAccount %s to become owned and available",
			client.ObjectKey{Namespace: deployment.Namespace, Name: sharedWebhookName})
	}

	// Provisioning the registrations requires the backend: an absent
	// Deployment would leave existing registrations silently pointing at
	// nothing while reconciliation reports success. Revoke them while
	// retrying until DSPO recreates the backend. This precedes the
	// annotation decode so invalid annotations cannot block revocation.
	rbac, registrations := platformWebhookResources(deployment.Namespace, nil)
	if backend == nil {
		if err := revokeAdmission(ctx, reader, rr, deployment, registrations, rbac); err != nil {
			return err
		}
		return fmt.Errorf("waiting for the shared webhook Deployment %s",
			client.ObjectKey{Namespace: deployment.Namespace, Name: sharedWebhookName})
	}

	// Annotations are part of the provisioning path only: a decode failure
	// must not block the revocation handled above.
	var customAnnotations map[string]string
	if value := dspoManagerEnv(deployment, "WEBHOOK_ANNOTATIONS"); value != "" {
		if err := json.Unmarshal([]byte(value), &customAnnotations); err != nil {
			return fmt.Errorf("decode platform webhook annotations: %w", err)
		}
	}
	rbac, registrations = platformWebhookResources(deployment.Namespace, customAnnotations)
	reconcile := func(objects []client.Object) error {
		for _, desired := range objects {
			if err := reconcilePlatformWebhookResource(ctx, rr, reader, deployment, desired, true); err != nil {
				return fmt.Errorf("reconcile shared webhook resource %s: %w", desired.GetName(), err)
			}
		}
		return nil
	}

	if err := reconcile(rbac); err != nil {
		return err
	}
	return reconcile(registrations)
}

// revokeAdmission removes the shared webhook admission registrations and then
// the RBAC grants, waiting for each registration to disappear in between. A
// returned wait error keeps the component retrying until revocation finishes.
func revokeAdmission(
	ctx context.Context, reader client.Reader, rr *types.ReconciliationRequest, deployment *appsv1.Deployment,
	registrations, rbac []client.Object,
) error {
	deleteOne := func(desired client.Object) error {
		if err := reconcilePlatformWebhookResource(ctx, rr, reader, deployment, desired, false); err != nil {
			return fmt.Errorf("reconcile shared webhook resource %s: %w", desired.GetName(), err)
		}
		return nil
	}
	for _, desired := range registrations {
		if err := deleteOne(desired); err != nil {
			return err
		}
	}
	// Delete returning successfully does not mean admission has stopped using the object.
	for _, registration := range registrations {
		err := reader.Get(ctx, client.ObjectKeyFromObject(registration), registration)
		if !k8serr.IsNotFound(err) {
			if err == nil {
				err = fmt.Errorf("waiting for the shared webhook admission %s to be removed",
					client.ObjectKeyFromObject(registration))
			}
			return err
		}
	}
	for _, desired := range rbac {
		if err := deleteOne(desired); err != nil {
			return err
		}
	}
	return nil
}

func sharedWebhookDeployment(ctx context.Context, reader client.Reader, namespace string) (*appsv1.Deployment, error) {
	backend := &appsv1.Deployment{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: sharedWebhookName}, backend); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return backend, nil
}

func sharedWebhookServiceAccount(ctx context.Context, reader client.Reader, namespace string) (*corev1.ServiceAccount, error) {
	account := &corev1.ServiceAccount{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: sharedWebhookName}, account); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return account, nil
}

func isScopedWebhookOwnedBy(object client.Object, manager *appsv1.Deployment) bool {
	owner := metav1.GetControllerOf(object)
	return owner != nil && owner.UID != "" && owner.UID == manager.UID &&
		owner.APIVersion == appsv1.SchemeGroupVersion.String() && owner.Kind == "Deployment" &&
		owner.Name == dspoServiceAccount && manager.Name == dspoServiceAccount && object.GetNamespace() == manager.Namespace
}

func usesNativeStore(spec corev1.PodSpec) bool {
	return slices.ContainsFunc(spec.Containers, func(container corev1.Container) bool {
		return container.Name == "ds-pipeline-api-server" && slices.Contains(container.Args, "--pipelinesStoreKubernetes=true")
	})
}

// createPlatformWebhookResource creates a shared webhook resource that does
// not exist yet, seeding the admission CA bundle from the ready backend.
func createPlatformWebhookResource(
	ctx context.Context, rr *types.ReconciliationRequest, reader client.Reader,
	deployment *appsv1.Deployment, desired client.Object,
) error {
	var webhookConfig *admissionregistrationv1.WebhookClientConfig
	switch webhook := desired.(type) {
	case *admissionregistrationv1.MutatingWebhookConfiguration:
		webhookConfig = &webhook.Webhooks[0].ClientConfig
	case *admissionregistrationv1.ValidatingWebhookConfiguration:
		webhookConfig = &webhook.Webhooks[0].ClientConfig
	}
	if webhookConfig != nil {
		bundle, err := readyWebhookCABundle(ctx, reader, deployment)
		if err != nil {
			return err
		}
		if len(bundle) == 0 {
			// A not-ready CA bundle must not silently defer admission; keep
			// the component retrying until the backend serves a bundle.
			return errors.New("waiting for the shared webhook CA bundle to become ready")
		}
		webhookConfig.CABundle = bundle
	}
	if err := ctrl.SetControllerReference(rr.Instance, desired, rr.Client.Scheme()); err != nil {
		return err
	}
	desired.SetResourceVersion("")
	desired.SetUID("")
	// Seed trust on creation. Subsequent applies leave the CA injector's field alone.
	return rr.Client.Create(ctx, desired, client.FieldOwner(webhookBootstrapFieldOwner))
}

// classifyExistingWebhookResource reports whether the platform may manage an
// existing shared webhook resource: directly controlled, legacy-managed with
// a proven release, or a rollback interrupted mid-release.
func classifyExistingWebhookResource(
	current client.Object, rr *types.ReconciliationRequest, deployment *appsv1.Deployment,
) (*metav1.OwnerReference, bool, bool, bool) {
	owner := metav1.GetControllerOf(current)
	controlled := owner != nil && isPlatformWebhookOwner(*owner, rr.Instance)
	markedLegacy := current.GetAnnotations()[manifestivalAnnotation] == manifestivalMarker
	releasedByPlatform := markedLegacy && slices.ContainsFunc(current.GetOwnerReferences(), func(ref metav1.OwnerReference) bool {
		return (ref.Controller == nil || !*ref.Controller) && isPlatformWebhookOwner(ref, rr.Instance)
	})
	// A rollback can leave the legacy controller reference pointing to a
	// replaced Deployment. Only a platform release proves that prior handoff.
	legacy := markedLegacy && owner != nil && owner.UID != "" && deployment.UID != "" &&
		owner.APIVersion == "apps/v1" && owner.Kind == "Deployment" &&
		owner.Name == deployment.Name && (owner.UID == deployment.UID || releasedByPlatform)
	interruptedRollback := owner == nil && releasedByPlatform
	return owner, controlled, legacy, interruptedRollback
}

func reconcilePlatformWebhookResource(
	ctx context.Context, rr *types.ReconciliationRequest, reader client.Reader,
	deployment *appsv1.Deployment, desired client.Object, needed bool,
) error {
	current, ok := desired.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("unexpected shared webhook object type %T", desired)
	}
	err := reader.Get(ctx, client.ObjectKeyFromObject(desired), current)
	switch {
	case k8serr.IsNotFound(err):
		if !needed {
			return nil
		}
		return createPlatformWebhookResource(ctx, rr, reader, deployment, desired)
	case err != nil:
		return err
	default:
		owner, controlled, legacy, interruptedRollback := classifyExistingWebhookResource(current, rr, deployment)
		if !controlled && !legacy && !interruptedRollback {
			if !needed {
				switch current.(type) {
				case *admissionregistrationv1.MutatingWebhookConfiguration, *admissionregistrationv1.ValidatingWebhookConfiguration:
					// A registration the platform cannot manage must surface as
					// an ownership error, not a silent decline: the revoke wait
					// loop would otherwise requeue forever on it.
					return fmt.Errorf("shared webhook resource %s is owned outside the data science pipelines component",
						client.ObjectKeyFromObject(current))
				}
				// Foreign RBAC objects have no wait loop; leaving them alone
				// keeps revocation from wedging on unrelated resources. Surface
				// the skip so a surviving foreign grant is visible: the binding
				// goes inert only once the shared webhook ServiceAccount is
				// gone, which the platform does not control here.
				log.FromContext(ctx).V(1).Info("Left a foreign shared webhook RBAC grant in place during revocation",
					"kind", fmt.Sprintf("%T", desired), "name", current.GetName())
				return nil
			}
			return errors.New("resource is owned outside the data science pipelines component")
		}
		if !needed {
			if current.GetDeletionTimestamp() != nil {
				return nil
			}
			uid, version := current.GetUID(), current.GetResourceVersion()

			return client.IgnoreNotFound(rr.Client.Delete(ctx, current, client.Preconditions{UID: &uid, ResourceVersion: &version}))
		}

		if legacy {
			// Transfer the legacy owner reference without replacing fields such as the service CA.
			current.SetOwnerReferences(slices.DeleteFunc(current.GetOwnerReferences(), func(ref metav1.OwnerReference) bool {
				return ref.UID == owner.UID
			}))
		}
		if !controlled {
			if err := ctrl.SetControllerReference(rr.Instance, current, rr.Client.Scheme()); err != nil {
				return err
			}
			if err := rr.Client.Update(ctx, current); err != nil {
				return err
			}
		}

		target, ok := desired.DeepCopyObject().(client.Object)
		if !ok {
			return fmt.Errorf("unexpected shared webhook object type %T", desired)
		}
		if err := ctrl.SetControllerReference(rr.Instance, target, rr.Client.Scheme()); err != nil {
			return err
		}
		if err := resources.EnsureGroupVersionKind(rr.Client.Scheme(), target); err != nil {
			return err
		}
		// UID makes apply fail if the checked object disappeared or was
		// replaced. ResourceVersion also prevents overwriting concurrent edits.
		target.SetUID(current.GetUID())
		target.SetResourceVersion(current.GetResourceVersion())
		return rr.Client.Patch(ctx, target, client.Apply, client.FieldOwner(webhookFieldOwner), client.ForceOwnership)
	}
}

func readyWebhookCABundle(ctx context.Context, reader client.Reader, manager *appsv1.Deployment) ([]byte, error) {
	backend, err := sharedWebhookDeployment(ctx, reader, manager.Namespace)
	if err != nil || backend == nil {
		return nil, err
	}
	if !isScopedWebhookOwnedBy(backend, manager) || !backend.DeletionTimestamp.IsZero() ||
		backend.Status.ObservedGeneration < backend.Generation || backend.Status.AvailableReplicas == 0 {
		return nil, nil
	}

	account, err := sharedWebhookServiceAccount(ctx, reader, manager.Namespace)
	if err != nil || account == nil {
		return nil, err
	}
	if !isScopedWebhookOwnedBy(account, manager) || !account.DeletionTimestamp.IsZero() {
		return nil, nil
	}

	key := client.ObjectKeyFromObject(backend)
	service := &corev1.Service{}
	if err := reader.Get(ctx, key, service); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !isScopedWebhookOwnedBy(service, manager) || !service.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	endpoints := &corev1.Endpoints{}
	if err := reader.Get(ctx, key, endpoints); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	hasReadyEndpoint := false
	for _, subset := range endpoints.Subsets {
		if !slices.ContainsFunc(subset.Ports, func(port corev1.EndpointPort) bool {
			return port.Name == "webhook" && port.Port == sharedWebhookPort
		}) {
			continue
		}
		for _, address := range subset.Addresses {
			current, err := webhookEndpointMatchesDeployment(ctx, reader, backend, address.TargetRef)
			if err != nil || !current {
				return nil, err
			}
			hasReadyEndpoint = true
		}
	}
	if !hasReadyEndpoint {
		return nil, nil
	}

	ca := &corev1.ConfigMap{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: manager.Namespace, Name: sharedWebhookCAConfigMap}, ca); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	bundle := ca.Data[sharedWebhookCAKey]
	if strings.TrimSpace(bundle) == "" {
		return nil, nil
	}
	return []byte(bundle), nil
}

func webhookEndpointMatchesDeployment(ctx context.Context, reader client.Reader, backend *appsv1.Deployment, target *corev1.ObjectReference) (bool, error) {
	if target == nil || target.Kind != "Pod" || target.Namespace != backend.Namespace || target.UID == "" {
		return false, nil
	}
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: target.Namespace, Name: target.Name}, pod); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if pod.UID != target.UID || !pod.DeletionTimestamp.IsZero() {
		return false, nil
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "ReplicaSet" {
		return false, nil
	}
	replicaSet := &appsv1.ReplicaSet{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: owner.Name}, replicaSet); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return replicaSet.UID == owner.UID && metav1.IsControlledBy(replicaSet, backend), nil
}

func dspoManagerEnv(deployment *appsv1.Deployment, name string) string {
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name != "manager" {
			continue
		}
		for _, variable := range container.Env {
			if variable.Name == name {
				return variable.Value
			}
		}
	}

	return ""
}
