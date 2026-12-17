package datasciencepipelines

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster/gvk"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/actions"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"
)

const (
	dspaAuthDelegationLabel  = "platform.opendatahub.io/dspa-auth-delegation"
	manifestivalAnnotation   = "manifestival"
	manifestivalMarker       = "new"
	dspaAuthDelegationPrefix = "ds-pipelines-auth-delegator-"
	legacyAuthBindingPrefix  = "ds-pipeline-ui-auth-delegator-"
)

var dspaAuthDelegatorRole = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: "system:auth-delegator"}

type dspaAuthDelegation struct {
	legacyName string
	subjects   []rbacv1.Subject
}

func authDelegationForDSPA(namespace, name string) dspaAuthDelegation {
	return dspaAuthDelegation{
		legacyName: legacyAuthBindingPrefix + namespace + "-" + name,
		subjects: []rbacv1.Subject{
			{Kind: rbacv1.ServiceAccountKind, Namespace: namespace, Name: "ds-pipeline-ui-" + name},
			{Kind: rbacv1.ServiceAccountKind, Namespace: namespace, Name: "ds-pipeline-" + name},
			{Kind: rbacv1.ServiceAccountKind, Namespace: namespace, Name: "ds-pipeline-metadata-envoy-" + name},
		},
	}
}

func configureDSPAAuthDelegation(reader client.Reader) actions.Fn {
	return func(ctx context.Context, rr *types.ReconciliationRequest) error {
		dspas, err := listDSPAs(ctx, reader)
		if err != nil || dspas == nil {
			return err
		}

		desired := map[string]dspaAuthDelegation{}
		dspaUIDs := make(map[client.ObjectKey]string, len(dspas.Items))
		preserve := sets.New[string]()
		var failures []error
		for _, dspa := range dspas.Items {
			uid := string(dspa.GetUID())
			dspaUIDs[client.ObjectKeyFromObject(&dspa)] = uid
			provision, err := dspaMayProvision(dspa)
			if err != nil {
				preserve.Insert(uid)
				failures = append(failures, err)
				continue
			}
			wanted := authDelegationForDSPA(dspa.GetNamespace(), dspa.GetName())
			if !provision {
				deployed, draining, err := authDelegationConsumers(ctx, reader, &dspa, wanted)
				// Pods without a verified Deployment can keep an existing binding
				// during drain, but cannot cause a new grant.
				if draining || err != nil {
					preserve.Insert(uid)
				}
				if err != nil {
					failures = append(failures, fmt.Errorf("inspect workloads for auth delegation in %s/%s: %w", dspa.GetNamespace(), dspa.GetName(), err))
					continue
				}
				if !deployed {
					continue
				}
			}

			desired[uid] = wanted
		}

		var bindings rbacv1.ClusterRoleBindingList
		err = reader.List(ctx, &bindings)
		if err != nil {
			return errors.Join(append(failures, fmt.Errorf("list DSPA auth delegation bindings: %w", err))...)
		}

		for i := range bindings.Items {
			binding := &bindings.Items[i]
			if !metav1.IsControlledBy(binding, rr.Instance) || binding.RoleRef != dspaAuthDelegatorRole {
				continue
			}
			uid, recognized := managedAuthBindingUID(binding, dspaUIDs)
			if !recognized || preserve.Has(uid) {
				continue
			}
			wanted, needed := desired[uid]

			delete(desired, uid)

			switch {
			case !needed:
				preconditions := client.Preconditions{UID: &binding.UID, ResourceVersion: &binding.ResourceVersion}
				err = client.IgnoreNotFound(rr.Client.Delete(ctx, binding, preconditions))
			case binding.Labels[dspaAuthDelegationLabel] != uid || !slices.Equal(binding.Subjects, wanted.subjects):
				if binding.Labels == nil {
					binding.Labels = make(map[string]string)
				}
				binding.Labels[dspaAuthDelegationLabel] = uid
				binding.Subjects = wanted.subjects
				err = rr.Client.Update(ctx, binding)
			default:
				err = nil
			}

			if err != nil {
				failures = append(failures, fmt.Errorf("reconcile DSPA auth delegation binding %s: %w", binding.Name, err))
			}
		}

		for uid, wanted := range desired {
			err = ensureDSPAAuthDelegation(ctx, rr, reader, uid, wanted)
			if err != nil {
				failures = append(failures, fmt.Errorf("ensure DSPA auth delegation for %s: %w", uid, err))
			}
		}

		return errors.Join(failures...)
	}
}

// managedAuthBindingUID recovers an owned binding when its UID label is missing.
func managedAuthBindingUID(binding *rbacv1.ClusterRoleBinding, dspaUIDs map[client.ObjectKey]string) (string, bool) {
	if uid := binding.Labels[dspaAuthDelegationLabel]; uid != "" {
		return uid, true
	}

	key, recognized := authBindingProject(binding)
	if !recognized {
		return "", false
	}
	if binding.Name == authDelegationForDSPA(key.Namespace, key.Name).legacyName {
		// An empty UID means that the DSPA identified by these subjects is gone.
		return dspaUIDs[key], true
	}
	uid, ok := strings.CutPrefix(binding.Name, dspaAuthDelegationPrefix)
	return uid, ok && uid != ""
}

func authDelegationConsumers(
	ctx context.Context, reader client.Reader, dspa *unstructured.Unstructured, wanted dspaAuthDelegation,
) (bool, bool, error) {
	// Each operand Deployment has the same name as its ServiceAccount.
	for _, subject := range wanted.subjects {
		deployment, err := deployedDSPAOperand(ctx, reader, dspa, subject.Name)
		if err != nil || deployment != nil {
			return deployment != nil, false, err
		}
	}
	draining, err := deletingDSPAHasOperandPod(ctx, reader, dspa, func(pod *corev1.Pod) bool {
		return slices.ContainsFunc(wanted.subjects, func(subject rbacv1.Subject) bool {
			return subject.Name == pod.Spec.ServiceAccountName
		})
	})
	return false, draining, err
}

func removeOrphanedLegacyAuthBindings(ctx context.Context, rr *types.ReconciliationRequest, reader client.Reader) error {
	var bindings rbacv1.ClusterRoleBindingList
	if err := reader.List(ctx, &bindings); err != nil {
		return fmt.Errorf("list legacy DSPA auth delegation bindings: %w", err)
	}

	var failures []error
	for i := range bindings.Items {
		binding := &bindings.Items[i]
		key, legacy := legacyAuthBindingDSPA(binding)
		// Finalizer-bearing orphans are left alone: a blocked deletion would
		// wedge the binding in terminating indefinitely.
		if !legacy || !binding.DeletionTimestamp.IsZero() || len(binding.Finalizers) > 0 {
			continue
		}
		dspa := &unstructured.Unstructured{}
		dspa.SetGroupVersionKind(dspaGVK)
		err := reader.Get(ctx, key, dspa)
		var status k8serr.APIStatus
		switch {
		case err == nil:
			if dspa.GetDeletionTimestamp() == nil || slices.Contains(dspa.GetFinalizers(), dspoDSPAFinalizer) {
				continue
			}
			wanted := authDelegationForDSPA(key.Namespace, key.Name)
			deployed, draining, err := authDelegationConsumers(ctx, reader, dspa, wanted)
			if err != nil {
				failures = append(failures, fmt.Errorf("inspect consumers of legacy DSPA auth delegation binding %s: %w", binding.Name, err))
				continue
			}
			if deployed || draining {
				continue
			}
		case k8serr.IsNotFound(err) && errors.As(err, &status):
			details := status.Status().Details
			// A missing API resource is not evidence that a specific DSPA is gone.
			if details == nil || details.Name != key.Name {
				failures = append(failures, fmt.Errorf("verify DSPA for legacy auth delegation binding %s: %w", binding.Name, err))
				continue
			}
		default:
			failures = append(failures, fmt.Errorf("verify DSPA for legacy auth delegation binding %s: %w", binding.Name, err))
			continue
		}

		preconditions := client.Preconditions{UID: &binding.UID, ResourceVersion: &binding.ResourceVersion}
		if err := client.IgnoreNotFound(rr.Client.Delete(ctx, binding, preconditions)); err != nil {
			failures = append(failures, fmt.Errorf("clean up legacy DSPA auth delegation binding %s: %w", binding.Name, err))
		}
	}
	return errors.Join(failures...)
}

func legacyAuthBindingDSPA(binding *rbacv1.ClusterRoleBinding) (client.ObjectKey, bool) {
	_, labelled := binding.Labels[dspaAuthDelegationLabel]
	if !strings.HasPrefix(binding.Name, legacyAuthBindingPrefix) || labelled ||
		len(binding.OwnerReferences) != 0 || binding.Annotations[manifestivalAnnotation] != manifestivalMarker ||
		binding.RoleRef != dspaAuthDelegatorRole || len(binding.Subjects) != 3 {
		return client.ObjectKey{}, false
	}

	key, recognized := authBindingProject(binding)
	return key, recognized && binding.Name == authDelegationForDSPA(key.Namespace, key.Name).legacyName
}

func authBindingProject(binding *rbacv1.ClusterRoleBinding) (client.ObjectKey, bool) {
	if len(binding.Subjects) != 3 {
		return client.ObjectKey{}, false
	}
	// The API-server ServiceAccount identifies the DSPA unambiguously even
	// where both the namespace and DSPA name contain hyphens.
	apiServer := binding.Subjects[1]
	name, ok := strings.CutPrefix(apiServer.Name, "ds-pipeline-")
	if !ok || name == "" || apiServer.Namespace == "" {
		return client.ObjectKey{}, false
	}
	wanted := authDelegationForDSPA(apiServer.Namespace, name)
	if !slices.Equal(binding.Subjects, wanted.subjects) {
		return client.ObjectKey{}, false
	}
	return client.ObjectKey{Namespace: apiServer.Namespace, Name: name}, true
}

func ensureDSPAAuthDelegation(
	ctx context.Context, rr *types.ReconciliationRequest, reader client.Reader,
	uid string, wanted dspaAuthDelegation,
) error {
	// Keep the currently used name for upgrades and old controllers. A name
	// collision must not change an unrelated binding's subjects or ownership.
	name := wanted.legacyName
	existing := &rbacv1.ClusterRoleBinding{}
	if len(name) > 253 {
		name = dspaAuthDelegationPrefix + uid
	} else {
		err := reader.Get(ctx, client.ObjectKey{Name: name}, existing)
		switch {
		case k8serr.IsNotFound(err):
		case err != nil:
			return err
		case existing.RoleRef == dspaAuthDelegatorRole && slices.Equal(existing.Subjects, wanted.subjects) &&
			((existing.Annotations[manifestivalAnnotation] == manifestivalMarker && len(existing.OwnerReferences) == 0 &&
				existing.DeletionTimestamp.IsZero() && len(existing.Finalizers) == 0) ||
				metav1.IsControlledBy(existing, rr.Instance)):
			// Adopting a legacy DSPO binding adds a controller reference to the
			// DSP instance. If the instance is deleted and recreated, k8s GC
			// removes the binding and token-review access drops for running
			// operands until the next requeue recreates it (~30s window). This
			// is accepted: pre-staging grants while legacy DSPO still runs is a
			// rollout requirement, and ownership must survive instance churn
			// for the cleanup path to see the binding at all.
			err = ctrl.SetControllerReference(rr.Instance, existing, rr.Client.Scheme())
			if err != nil {
				return err
			}

			if existing.Labels == nil {
				existing.Labels = make(map[string]string)
			}

			existing.Labels[dspaAuthDelegationLabel] = uid

			return rr.Client.Update(ctx, existing)
		default:
			name = dspaAuthDelegationPrefix + uid
		}
	}

	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{dspaAuthDelegationLabel: uid},
		},
		RoleRef:  dspaAuthDelegatorRole,
		Subjects: wanted.subjects,
	}
	if err := ctrl.SetControllerReference(rr.Instance, binding, rr.Client.Scheme()); err != nil {
		return err
	}

	return rr.Client.Create(ctx, binding)
}
