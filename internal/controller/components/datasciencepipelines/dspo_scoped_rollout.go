package datasciencepipelines

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster/gvk"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/resources"
)

const scopedRHOAIOverlay = "overlays/rhoai-scoped"

func preferScopedRHOAIOverlay(manifest types.ManifestInfo) (types.ManifestInfo, error) {
	if manifest.SourcePath != rhoaiOverlaySourcePath {
		return manifest, nil
	}

	scoped := manifest
	scoped.SourcePath = scopedRHOAIOverlay
	if _, err := os.Stat(scoped.String()); err != nil {
		if os.IsNotExist(err) {
			return manifest, nil
		}

		return manifest, fmt.Errorf("look up scoped DSPO overlay: %w", err)
	}

	return scoped, nil
}

func scopedDSPAManifests(rr *types.ReconciliationRequest) (bool, error) {
	for i := range rr.Resources {
		rendered := &rr.Resources[i]
		if rendered.GroupVersionKind() != gvk.Deployment || rendered.GetName() != dspoServiceAccount ||
			rendered.GetNamespace() != rr.DSCI.Spec.ApplicationsNamespace {
			continue
		}
		deployment := &appsv1.Deployment{}
		if err := resources.ObjectFromUnstructured(rr.Client.Scheme(), rendered, deployment); err != nil {
			return false, fmt.Errorf("read rendered DSPO Deployment: %w", err)
		}
		return dspoManagerEnv(deployment, "DSPO_PLATFORM_MANAGED_RBAC") == "true", nil
	}
	return false, nil
}

func completeScopedDSPORollout(ctx context.Context, rr *types.ReconciliationRequest, reader client.Reader, grantsReady bool) error {
	scoped, err := scopedDSPAManifests(rr)
	if err != nil || !scoped {
		return err
	}

	deployment := &appsv1.Deployment{}
	key := client.ObjectKey{Name: dspoServiceAccount, Namespace: rr.DSCI.Spec.ApplicationsNamespace}
	err = reader.Get(ctx, key, deployment)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if !scopedDSPORolloutComplete(deployment) {
		return nil
	}

	// Reconcile the shared webhook regardless of runtime confirmation: an
	// absent backend or ServiceAccount must revoke failurePolicy: Fail
	// registrations even while DSPO recovery is pending, or PipelineVersion
	// writes are rejected against a backend that does not exist.
	webhookErr := reconcilePlatformWebhook(ctx, rr, reader, deployment)

	confirmed, err := scopedDSPORuntimeConfirmed(ctx, reader, deployment)
	if err != nil || !confirmed {
		return errors.Join(webhookErr, err)
	}

	dspas, err := listDSPAs(ctx, reader)
	if err != nil || dspas == nil {
		return errors.Join(webhookErr, err)
	}
	cleanupErr := finalizeDSPAsInTerminatingNamespaces(ctx, rr, reader, dspas)
	if err := errors.Join(webhookErr, cleanupErr); err != nil {
		return err
	}

	if !grantsReady {
		return nil
	}

	legacyBindingsPresent := false
	for _, bindingSuffix := range []string{"manager-role", "manager-argo-role"} {
		binding := &rbacv1.ClusterRoleBinding{}
		roleName := LegacyComponentName + "-" + bindingSuffix
		key := client.ObjectKey{Name: roleName + "binding"}
		err := reader.Get(ctx, key, binding)
		if k8serr.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		legacyBindingsPresent = true
		if !metav1.IsControlledBy(binding, rr.Instance) || binding.RoleRef.Name != roleName ||
			binding.RoleRef.Kind != gvk.ClusterRole.Kind || binding.RoleRef.APIGroup != rbacv1.GroupName {
			return fmt.Errorf("legacy binding %s is not managed by the data science pipelines component", key.Name)
		}

		preconditions := client.Preconditions{UID: &binding.UID, ResourceVersion: &binding.ResourceVersion}
		if err = client.IgnoreNotFound(rr.Client.Delete(ctx, binding, preconditions)); err != nil {
			return fmt.Errorf("remove legacy DSPO binding %s: %w", key.Name, err)
		}
	}

	if legacyBindingsPresent {
		// A successful deletion request can still leave a terminating binding.
		return nil
	}
	return removeOrphanedLegacyAuthBindings(ctx, rr, reader)
}

func scopedDSPORolloutComplete(deployment *appsv1.Deployment) bool {
	if dspoManagerEnv(deployment, "DSPO_PLATFORM_MANAGED_RBAC") != "true" || deployment.Spec.Replicas == nil {
		return false
	}

	replicas := *deployment.Spec.Replicas

	return replicas > 0 && deployment.Status.ObservedGeneration >= deployment.Generation &&
		deployment.Status.Replicas == replicas && deployment.Status.UpdatedReplicas == replicas &&
		deployment.Status.AvailableReplicas == replicas
}

func scopedDSPORuntimeConfirmed(ctx context.Context, reader client.Reader, deployment *appsv1.Deployment) (bool, error) {
	lease := &coordinationv1.Lease{}
	leaseKey := client.ObjectKey{Name: "data-science-pipelines-operator-scoped-rbac", Namespace: deployment.Namespace}
	if err := reader.Get(ctx, leaseKey, lease); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if lease.Spec.HolderIdentity == nil || deployment.Spec.Selector == nil {
		return false, nil
	}

	name, uid, ok := strings.Cut(*lease.Spec.HolderIdentity, "/")
	if !ok || name == "" || uid == "" {
		return false, nil
	}

	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name, Namespace: deployment.Namespace}, pod); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if string(pod.UID) != uid || pod.Spec.ServiceAccountName != dspoServiceAccount || !pod.DeletionTimestamp.IsZero() {
		return false, nil
	}

	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return false, err
	}
	if !selector.Matches(labels.Set(pod.Labels)) {
		return false, nil
	}

	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue, nil
		}
	}

	return false, nil
}
