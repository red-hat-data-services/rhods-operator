package datasciencepipelines

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster/gvk"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/actions"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/actions/gc"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"

	_ "embed"
)

const (
	dspaScopedRoleName = "data-science-pipelines-operator-dspa-namespace-v1"
	dspaStatusRoleName = "data-science-pipelines-operator-dspa-status-v1"
	dspoServiceAccount = "data-science-pipelines-operator-controller-manager"
	dspoDSPAFinalizer  = "datasciencepipelinesapplications.opendatahub.io/finalizer"
)

var dspaGVK = schema.GroupVersionKind{
	Group: "datasciencepipelinesapplications.opendatahub.io", Version: "v1", Kind: "DataSciencePipelinesApplication",
}

//go:embed dspa_namespace_role.yaml
var dspaNamespaceRoleYAML []byte

func addDSPANamespaceRole(_ context.Context, rr *types.ReconciliationRequest) error {
	var role rbacv1.ClusterRole
	if err := yaml.UnmarshalStrict(dspaNamespaceRoleYAML, &role); err != nil {
		return fmt.Errorf("load DSPO namespace role: %w", err)
	}

	statusRole := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: dspaStatusRoleName},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{dspaGVK.Group},
			Resources: []string{"datasciencepipelinesapplications/status"},
			Verbs:     []string{"update"},
		}},
	}
	return rr.AddResources(&role, statusRole)
}

func listDSPAs(ctx context.Context, reader client.Reader) (*unstructured.UnstructuredList, error) {
	dspas := &unstructured.UnstructuredList{}
	dspas.SetGroupVersionKind(dspaGVK.GroupVersion().WithKind(dspaGVK.Kind + "List"))
	if err := reader.List(ctx, dspas); err != nil {
		if meta.IsNoMatchError(err) || k8serr.IsNotFound(err) {
			// The component installs the DSPA CRD on a fresh cluster.
			return nil, nil
		}

		return nil, fmt.Errorf("list DSPAs for project grants: %w", err)
	}

	return dspas, nil
}

func dspaMayProvision(dspa unstructured.Unstructured) (bool, error) {
	if dspa.GetDeletionTimestamp() != nil {
		return false, nil
	}
	version, found, err := unstructured.NestedString(dspa.Object, "spec", "dspVersion")
	if err != nil {
		return false, fmt.Errorf("read DSP version for %s/%s: %w", dspa.GetNamespace(), dspa.GetName(), err)
	}
	// The served v1 API defaults an unspecified version to v2.
	return !found || version == "v2", nil
}

func deployedDSPAOperand(ctx context.Context, reader client.Reader, dspa *unstructured.Unstructured, name string) (*appsv1.Deployment, error) {
	// An unrelated finalizer can keep a deleting DSPA and its operands around
	// after DSPO has released its own finalizer.
	if dspa.GetDeletionTimestamp() == nil && !slices.Contains(dspa.GetFinalizers(), dspoDSPAFinalizer) {
		return nil, nil
	}
	server := &appsv1.Deployment{}
	key := client.ObjectKey{Namespace: dspa.GetNamespace(), Name: name}
	if err := reader.Get(ctx, key, server); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(server, dspa) {
		return nil, nil
	}
	return server, nil
}

func deletingDSPAHasOperandPod(
	ctx context.Context, reader client.Reader, dspa *unstructured.Unstructured, matches func(*corev1.Pod) bool,
) (bool, error) {
	if dspa.GetDeletionTimestamp() == nil {
		return false, nil
	}
	// Garbage collection can remove Deployments and ReplicaSets before their
	// Pods finish draining. Use the operand labels and ServiceAccount then.
	var pods corev1.PodList
	labels := client.MatchingLabels{"component": "data-science-pipelines", "dspa": dspa.GetName()}
	if err := reader.List(ctx, &pods, client.InNamespace(dspa.GetNamespace()), labels); err != nil {
		return false, fmt.Errorf("list draining operand pods: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed &&
			pod.Labels["app"] == pod.Spec.ServiceAccountName && matches(pod) {
			return true, nil
		}
	}
	return false, nil
}

func configureDSPANamespaceGrants(reader client.Reader) actions.Fn {
	return func(ctx context.Context, rr *types.ReconciliationRequest) error {
		dspas, err := listDSPAs(ctx, reader)
		if err != nil || dspas == nil {
			return err
		}

		desiredRoles := map[string]string{}
		unconfirmed := sets.New[string]()
		deletingDSPANamespaces := sets.New[string]()
		var failures []error
		for _, dspa := range dspas.Items {
			namespace := dspa.GetNamespace()
			deleting := dspa.GetDeletionTimestamp() != nil
			if deleting {
				deletingDSPANamespaces.Insert(namespace)
			}
			// Keep operand permissions while DSPO still owns finalization.
			if slices.Contains(dspa.GetFinalizers(), dspoDSPAFinalizer) {
				desiredRoles[namespace] = dspaScopedRoleName
				continue
			}
			if deleting {
				continue
			}
			provision, err := dspaMayProvision(dspa)
			if err != nil {
				unconfirmed.Insert(namespace)
				failures = append(failures, err)
				continue
			}
			if provision {
				desiredRoles[namespace] = dspaScopedRoleName
			} else if desiredRoles[namespace] == "" {
				desiredRoles[namespace] = dspaStatusRoleName
			}
		}

		bindingsByNamespace := map[string][]rbacv1.RoleBinding{}
		for _, role := range []string{dspaScopedRoleName, dspaStatusRoleName} {
			for _, name := range dspaBindingNames(rr, role) {
				var bindings rbacv1.RoleBindingList
				// Use names because project bindings can be outside the cache or lose their labels.
				if err := reader.List(ctx, &bindings, client.MatchingFields{"metadata.name": name}); err != nil {
					return errors.Join(append(failures,
						fmt.Errorf("list DSPO namespace bindings named %s: %w", name, err))...)
				}
				for _, binding := range bindings.Items {
					bindingsByNamespace[binding.Namespace] = append(bindingsByNamespace[binding.Namespace], binding)
				}
			}
		}

		for namespace, bindings := range bindingsByNamespace {
			if desiredRoles[namespace] == "" && !unconfirmed.Has(namespace) {
				failures = append(failures, removeDSPAGrants(ctx, rr, bindings, ""))
			}
		}
		for _, namespace := range slices.Sorted(maps.Keys(desiredRoles)) {
			role := desiredRoles[namespace]
			if role == dspaStatusRoleName && unconfirmed.Has(namespace) {
				continue
			}
			if deletingDSPANamespaces.Has(namespace) {
				terminating, err := namespaceTerminating(ctx, reader, namespace)
				if err != nil {
					failures = append(failures, fmt.Errorf("check namespace %s before reconciling its DSPO grant: %w", namespace, err))
					continue
				}
				if terminating {
					// Namespace cleanup may already have removed the binding.
					continue
				}
			}
			bindings := bindingsByNamespace[namespace]
			if err := ensureDSPAGrant(ctx, rr, role, namespace, bindings); err != nil {
				failures = append(failures, fmt.Errorf("ensure DSPO namespace grant in %s: %w", namespace, err))
				// Keep the other grant until the desired one is confirmed
				// healthy, so the project never ends up without a working
				// grant: status access must survive a full-grant failure, and
				// the full grant must survive a status-grant failure.
				continue
			}
			failures = append(failures, removeDSPAGrants(ctx, rr, bindings, role))
		}

		return errors.Join(failures...)
	}
}

func namespaceTerminating(ctx context.Context, reader client.Reader, name string) (bool, error) {
	namespace := &corev1.Namespace{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, namespace); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return !namespace.DeletionTimestamp.IsZero(), nil
}

func finalizeDSPAsInTerminatingNamespaces(
	ctx context.Context, rr *types.ReconciliationRequest, reader client.Reader, dspas *unstructured.UnstructuredList,
) error {
	var namespaces corev1.NamespaceList
	if err := reader.List(ctx, &namespaces, client.MatchingFields{"status.phase": string(corev1.NamespaceTerminating)}); err != nil {
		return fmt.Errorf("list terminating namespaces: %w", err)
	}

	// Namespace cleanup can remove the Deployment, ReplicaSet, and DSPA
	// before the native API pod is gone.
	drained := sets.New[string]()
	var failures []error
	for _, namespace := range namespaces.Items {
		if namespace.DeletionTimestamp.IsZero() {
			continue
		}
		hasNativePods, err := namespaceHasNativeAPIPods(ctx, reader, namespace.Name)
		if err != nil {
			failures = append(failures, fmt.Errorf("check native API pods in terminating project %s: %w", namespace.Name, err))
			continue
		}
		if hasNativePods {
			// The native API pod still serves requests; keep the DSPA
			// finalized state until it drains.
			continue
		}
		drained.Insert(namespace.Name)
	}

	for i := range dspas.Items {
		dspa := &dspas.Items[i]
		namespace := dspa.GetNamespace()
		if !drained.Has(namespace) || dspa.GetDeletionTimestamp() == nil || !slices.Contains(dspa.GetFinalizers(), dspoDSPAFinalizer) {
			continue
		}

		patched := dspa.DeepCopy()
		patched.SetFinalizers(slices.DeleteFunc(patched.GetFinalizers(), func(finalizer string) bool {
			return finalizer == dspoDSPAFinalizer
		}))
		patch := client.MergeFromWithOptions(dspa, client.MergeFromWithOptimisticLock{})
		if err := client.IgnoreNotFound(rr.Client.Patch(ctx, patched, patch)); err != nil {
			failures = append(failures, fmt.Errorf("finish scoped DSPA finalization for %s/%s: %w", namespace, dspa.GetName(), err))
		}
	}
	return errors.Join(failures...)
}

func namespaceHasNativeAPIPods(ctx context.Context, reader client.Reader, namespace string) (bool, error) {
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels{"component": "data-science-pipelines"}); err != nil {
		return false, err
	}
	// Namespace cleanup can remove a Deployment or ReplicaSet before its
	// pods disappear. Inspect the remaining pod templates directly.
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed && usesNativeStore(pod.Spec) {
			return true, nil
		}
	}
	return false, nil
}

// ensureDSPAGrant binds the shared DSPO manager ServiceAccount into a DSPA
// project. This is scope reduction, not isolation: RBAC is additive, so the
// single ServiceAccount can read the granted resources (including secrets)
// in every project that has a DSPA. That removes the cluster-wide access the
// broad legacy bindings granted; true per-project isolation would require a
// per-project DSPO identity, which this design does not provide.
func ensureDSPAGrant(ctx context.Context, rr *types.ReconciliationRequest, role, namespace string, bindings []rbacv1.RoleBinding) error {
	roleRef := dspaBindingRoleRef(role)
	subjects := dspaGrantSubjects(rr)
	occupied := sets.New[string]()

	for i := range bindings {
		binding := &bindings[i]
		occupied.Insert(binding.Name)

		if binding.RoleRef != roleRef {
			continue
		}
		if !metav1.IsControlledBy(binding, rr.Instance) {
			// Earlier platform images placed these bindings without an owner
			// reference. Reclaim the ones that grant exactly our subject so
			// stale grants do not block the conventional names forever.
			// Terminating or finalizer-bearing bindings are left alone: an
			// adopted finalizer would wedge provisioning on this project when
			// the binding can never finish deleting.
			if len(binding.OwnerReferences) == 0 && binding.Name == role && slices.Equal(binding.Subjects, subjects) &&
				binding.DeletionTimestamp.IsZero() && len(binding.Finalizers) == 0 {
				if err := ctrl.SetControllerReference(rr.Instance, binding, rr.Client.Scheme()); err != nil {
					return err
				}
				return rr.Client.Update(ctx, binding)
			}
			continue
		}

		if !binding.DeletionTimestamp.IsZero() {
			return fmt.Errorf("binding %s is still terminating", binding.Name)
		}

		if slices.Equal(binding.Subjects, subjects) {
			return nil
		}

		binding.Subjects = subjects

		return rr.Client.Update(ctx, binding)
	}

	for _, name := range dspaBindingNames(rr, role) {
		if occupied.Has(name) {
			continue
		}

		binding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			RoleRef:    roleRef,
			Subjects:   subjects,
		}
		if err := ctrl.SetControllerReference(rr.Instance, binding, rr.Client.Scheme()); err != nil {
			return err
		}

		return rr.Client.Create(ctx, binding)
	}

	return errors.New("both DSPO namespace binding names are in use")
}

func dspaBindingNames(rr *types.ReconciliationRequest, role string) [2]string {
	// The component-specific name keeps an unrelated binding at the
	// conventional name from blocking onboarding for this project.
	return [2]string{role, role + "-" + string(rr.Instance.GetUID())}
}

func dspaBindingRoleRef(role string) rbacv1.RoleRef {
	return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: role}
}

func dspaGrantSubjects(rr *types.ReconciliationRequest) []rbacv1.Subject {
	return []rbacv1.Subject{{
		Kind: rbacv1.ServiceAccountKind, Name: dspoServiceAccount, Namespace: rr.DSCI.Spec.ApplicationsNamespace,
	}}
}

func removeDSPAGrants(ctx context.Context, rr *types.ReconciliationRequest, bindings []rbacv1.RoleBinding, keepRole string) error {
	subjects := dspaGrantSubjects(rr)
	var failures []error
	for i := range bindings {
		binding := &bindings[i]
		role := binding.RoleRef.Name
		// Ownerless bindings that grant exactly our subject at the conventional
		// name were placed by earlier platform images; remove them with the
		// controlled ones so stale grants do not persist forever. Terminating
		// or finalizer-bearing orphans are left alone: a blocked deletion
		// would wedge the conventional name and provisioning on this project.
		orphaned := len(binding.OwnerReferences) == 0 && binding.Name == role && slices.Equal(binding.Subjects, subjects) &&
			binding.DeletionTimestamp.IsZero() && len(binding.Finalizers) == 0
		if role == keepRole || (role != dspaScopedRoleName && role != dspaStatusRoleName) ||
			binding.RoleRef != dspaBindingRoleRef(role) || (!metav1.IsControlledBy(binding, rr.Instance) && !orphaned) {
			continue
		}
		preconditions := client.Preconditions{UID: &binding.UID, ResourceVersion: &binding.ResourceVersion}
		if err := client.IgnoreNotFound(rr.Client.Delete(ctx, binding, preconditions)); err != nil {
			failures = append(failures, fmt.Errorf("delete DSPO namespace grant %s/%s: %w", binding.Namespace, binding.Name, err))
		}
	}
	return errors.Join(failures...)
}

func dspaGrantGC(rr *types.ReconciliationRequest, obj unstructured.Unstructured) (bool, error) {
	// The dedicated grant action manages these bindings, including bindings
	// placed by earlier platform images with the generic deployment labels.
	if obj.GroupVersionKind() == gvk.RoleBinding {
		for _, role := range []string{dspaScopedRoleName, dspaStatusRoleName} {
			names := dspaBindingNames(rr, role)
			if slices.Contains(names[:], obj.GetName()) {
				return false, nil
			}
		}
	}

	// Retire the broad bindings only after the scoped controller is deployed
	// and the platform grants have reconciled successfully.
	if obj.GroupVersionKind() == gvk.ClusterRoleBinding {
		switch obj.GetName() {
		case LegacyComponentName + "-manager-rolebinding", LegacyComponentName + "-manager-argo-rolebinding":
			scoped, err := scopedDSPAManifests(rr)
			if err != nil || scoped {
				return false, err
			}
		}
	}

	return gc.DefaultObjectPredicate(rr, obj)
}
