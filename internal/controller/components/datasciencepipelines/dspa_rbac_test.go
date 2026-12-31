//nolint:testpackage
package datasciencepipelines

import (
	"context"
	"errors"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	componentApi "github.com/opendatahub-io/opendatahub-operator/v2/api/components/v1alpha1"
	dsciv1 "github.com/opendatahub-io/opendatahub-operator/v2/api/dscinitialization/v1"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster/gvk"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/utils/test/fakeclient"

	. "github.com/onsi/gomega"
)

const firstGrantProject = "first-project"

func TestDSPANamespaceGrantsFollowDSPADeletion(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	lastDSPA := grantTestDSPA("second-project", "sample")
	terminating := metav1.Now()
	lastDSPA.SetDeletionTimestamp(&terminating)
	lastDSPA.SetFinalizers([]string{dspoDSPAFinalizer, "example.test/other"})
	rr := dspaGrantRequest(t, grantTestDSPA("kubeflow", "sample"), grantTestDSPA("kubeflow", "another"), lastDSPA)

	reconcile := configureDSPANamespaceGrants(rr.Client)
	g.Expect(reconcile(ctx, rr)).To(Succeed())

	var bindings rbacv1.RoleBindingList
	g.Expect(rr.Client.List(ctx, &bindings)).To(Succeed())
	g.Expect(bindings.Items).To(HaveLen(2))

	g.Expect(rr.Client.Get(ctx, client.ObjectKeyFromObject(lastDSPA), lastDSPA)).To(Succeed())
	lastDSPA.SetFinalizers([]string{"example.test/other"})
	g.Expect(rr.Client.Update(ctx, lastDSPA)).To(Succeed())
	g.Expect(reconcile(ctx, rr)).To(Succeed())

	g.Expect(rr.Client.List(ctx, &bindings)).To(Succeed())
	g.Expect(bindings.Items).To(HaveLen(1))
	g.Expect(bindings.Items[0].Namespace).To(Equal("kubeflow"))
	g.Expect(rr.Client.Get(ctx, client.ObjectKeyFromObject(lastDSPA), lastDSPA)).To(Succeed())
	g.Expect(lastDSPA.GetDeletionTimestamp()).NotTo(BeNil())
}

func TestDSPAGrantDefaultsOnlyAnOmittedVersion(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	omitted := grantTestDSPA(firstGrantProject, "omitted")
	unstructured.RemoveNestedField(omitted.Object, "spec", "dspVersion")
	empty := grantTestDSPA("second-project", "empty")
	g.Expect(unstructured.SetNestedField(empty.Object, "", "spec", "dspVersion")).To(Succeed())
	rr := dspaGrantRequest(t, omitted, empty)

	g.Expect(configureDSPANamespaceGrants(rr.Client)(ctx, rr)).To(Succeed())
	var bindings rbacv1.RoleBindingList
	g.Expect(rr.Client.List(ctx, &bindings)).To(Succeed())
	roles := map[string]string{}
	for _, binding := range bindings.Items {
		roles[binding.Namespace] = binding.RoleRef.Name
	}
	g.Expect(roles).To(Equal(map[string]string{
		firstGrantProject: dspaScopedRoleName,
		"second-project":  dspaStatusRoleName,
	}))
}

func TestUnsupportedDSPAGrantTracksOperandCleanup(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	dspa := grantTestDSPA(firstGrantProject, "sample")
	g.Expect(unstructured.SetNestedField(dspa.Object, "unsupported", "spec", "dspVersion")).To(Succeed())
	rr := dspaGrantRequest(t, dspa)
	reconcile := configureDSPANamespaceGrants(rr.Client)

	expectRole := func(role string) {
		t.Helper()
		g.Expect(reconcile(ctx, rr)).To(Succeed())
		var grants rbacv1.RoleBindingList
		g.Expect(rr.Client.List(ctx, &grants, client.InNamespace(firstGrantProject))).To(Succeed())
		g.Expect(grants.Items).To(HaveLen(1))
		g.Expect(grants.Items[0].RoleRef.Name).To(Equal(role))
	}

	expectRole(dspaStatusRoleName)

	// A supported DSPA in the same project takes precedence over status-only grants.
	healthy := grantTestDSPA(firstGrantProject, "healthy")
	healthy.SetFinalizers([]string{dspoDSPAFinalizer})
	g.Expect(rr.Client.Create(ctx, healthy)).To(Succeed())
	expectRole(dspaScopedRoleName)

	g.Expect(unstructured.SetNestedField(healthy.Object, "unsupported", "spec", "dspVersion")).To(Succeed())
	g.Expect(rr.Client.Update(ctx, healthy)).To(Succeed())
	expectRole(dspaScopedRoleName)

	g.Expect(rr.Client.Delete(ctx, healthy)).To(Succeed())
	expectRole(dspaScopedRoleName)
	g.Expect(rr.Client.Get(ctx, client.ObjectKeyFromObject(healthy), healthy)).To(Succeed())
	healthy.SetFinalizers(nil)
	g.Expect(rr.Client.Update(ctx, healthy)).To(Succeed())
	expectRole(dspaStatusRoleName)

	g.Expect(rr.Client.Delete(ctx, dspa)).To(Succeed())
	g.Expect(reconcile(ctx, rr)).To(Succeed())
	var grants rbacv1.RoleBindingList
	g.Expect(rr.Client.List(ctx, &grants, client.InNamespace(firstGrantProject))).To(Succeed())
	g.Expect(grants.Items).To(BeEmpty())
}

func TestDSPAGrantTransitionOnBindingCreateFailure(t *testing.T) {
	for _, tc := range []struct {
		name, initialVersion, nextVersion string
		wantRoles                         []string
	}{
		{"keep status until operand access is granted", "unsupported", "v2", []string{dspaStatusRoleName}},
		// The stronger grant is only revoked once the status grant is confirmed
		// healthy, so a create failure leaves it in place for one more pass.
		{"keep operand access until status grant is granted", "v2", "unsupported", []string{dspaScopedRoleName}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			dspa := grantTestDSPA(firstGrantProject, "sample")
			g.Expect(unstructured.SetNestedField(dspa.Object, tc.initialVersion, "spec", "dspVersion")).To(Succeed())
			rr := dspaGrantRequest(t, dspa)
			reconcile := configureDSPANamespaceGrants(rr.Client)
			g.Expect(reconcile(ctx, rr)).To(Succeed())

			g.Expect(unstructured.SetNestedField(dspa.Object, tc.nextVersion, "spec", "dspVersion")).To(Succeed())
			g.Expect(rr.Client.Update(ctx, dspa)).To(Succeed())
			rr.Client = &rejectRoleBindingCreate{Client: rr.Client}
			g.Expect(reconcile(ctx, rr)).To(MatchError(ContainSubstring("project unavailable")))

			var bindings rbacv1.RoleBindingList
			g.Expect(rr.Client.List(ctx, &bindings, client.InNamespace(firstGrantProject))).To(Succeed())
			var roles []string
			for _, grant := range bindings.Items {
				roles = append(roles, grant.RoleRef.Name)
			}
			g.Expect(roles).To(Equal(tc.wantRoles))
		})
	}
}

func TestDSPANamespaceGrantsWaitForCRD(t *testing.T) {
	g := NewWithT(t)
	cli, err := fakeclient.New(fakeclient.WithInterceptorFuncs(interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return &meta.NoKindMatchError{GroupKind: dspaGVK.GroupKind()}
		},
	}))
	g.Expect(err).NotTo(HaveOccurred())
	rr := &types.ReconciliationRequest{Client: cli, DSCI: &dsciv1.DSCInitialization{}}
	rr.DSCI.Spec.ApplicationsNamespace = "redhat-ods-applications"

	// A missing DSPA CRD makes the action a no-op instead of an error.
	g.Expect(configureDSPANamespaceGrants(cli)(t.Context(), rr)).To(Succeed())
}

func TestDSPAGrantsPreservedWhenDSPAListFails(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	rr := dspaGrantRequest(t, grantTestDSPA(firstGrantProject, "sample"))
	g.Expect(configureDSPANamespaceGrants(rr.Client)(ctx, rr)).To(Succeed())
	base, ok := rr.Client.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	reader := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, api client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if list.GetObjectKind().GroupVersionKind().Kind == dspaGVK.Kind+"List" {
				return errors.New("DSPA list unavailable")
			}
			return api.List(ctx, list, opts...)
		},
	})

	g.Expect(configureDSPANamespaceGrants(reader)(ctx, rr)).To(MatchError(ContainSubstring("DSPA list unavailable")))
	key := client.ObjectKey{Namespace: firstGrantProject, Name: dspaScopedRoleName}
	g.Expect(rr.Client.Get(ctx, key, &rbacv1.RoleBinding{})).To(Succeed())
}

func TestDSPAGrantCleanupPreservesBindingOwnedByAnotherInstance(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: dspaScopedRoleName, Namespace: "workload-project",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: componentApi.GroupVersion.String(), Kind: "DataSciencePipelines",
				Name: componentApi.DataSciencePipelinesInstanceName, UID: "another-uid", Controller: new(true),
			}},
		},
		RoleRef: dspaBindingRoleRef(dspaScopedRoleName),
	}
	rr := dspaGrantRequest(t, binding)

	g.Expect(configureDSPANamespaceGrants(rr.Client)(ctx, rr)).To(Succeed())
	g.Expect(rr.Client.Get(ctx, client.ObjectKeyFromObject(binding), &rbacv1.RoleBinding{})).To(Succeed())
}

func TestDSPAGrantsPreserveConflictingBindings(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	conflict := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: dspaScopedRoleName, Namespace: firstGrantProject},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: "other-role"},
	}
	rr := dspaGrantRequest(t, conflict, grantTestDSPA(firstGrantProject, "sample"), grantTestDSPA("second-project", "sample"))

	g.Expect(configureDSPANamespaceGrants(rr.Client)(ctx, rr)).To(Succeed())

	current := &rbacv1.RoleBinding{}
	g.Expect(rr.Client.Get(ctx, client.ObjectKeyFromObject(conflict), current)).To(Succeed())
	g.Expect(current.RoleRef).To(Equal(conflict.RoleRef))
	g.Expect(current.OwnerReferences).To(BeEmpty())

	for _, namespace := range []string{firstGrantProject, "second-project"} {
		var bindings rbacv1.RoleBindingList
		g.Expect(rr.Client.List(ctx, &bindings, client.InNamespace(namespace))).To(Succeed())

		var owned []rbacv1.RoleBinding

		for _, binding := range bindings.Items {
			if metav1.IsControlledBy(&binding, rr.Instance) {
				owned = append(owned, binding)
			}
		}

		g.Expect(owned).To(HaveLen(1), "expected exactly one managed grant in %s", namespace)
		g.Expect(owned[0].RoleRef.Name).To(Equal(dspaScopedRoleName))
	}
}

func TestDSPAGrantFailsWhenBothBindingNamesAreOccupied(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	conflicts := []client.Object{
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: dspaScopedRoleName, Namespace: firstGrantProject},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: "other-role"},
		},
		&rbacv1.RoleBinding{
			// A foreign binding at the UID-suffixed fallback name leaves no
			// candidate name for the managed grant.
			ObjectMeta: metav1.ObjectMeta{Name: dspaScopedRoleName + "-component-uid", Namespace: firstGrantProject},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: "other-role"},
		},
	}
	rr := dspaGrantRequest(t, append(conflicts, grantTestDSPA(firstGrantProject, "sample"))...)

	g.Expect(configureDSPANamespaceGrants(rr.Client)(ctx, rr)).
		To(MatchError(ContainSubstring("both DSPO namespace binding names are in use")))
}

func TestDSPAAuthDelegationFallsBackToUIDNameForLongNames(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	// A legacy name longer than 253 characters is not a legal object name.
	wanted := authDelegationForDSPA(strings.Repeat("n", 200), strings.Repeat("d", 200))
	g.Expect(len(wanted.legacyName)).To(BeNumerically(">", 253))
	rr := dspaGrantRequest(t)

	g.Expect(ensureDSPAAuthDelegation(ctx, rr, rr.Client, "dspa-uid", wanted)).To(Succeed())

	binding := &rbacv1.ClusterRoleBinding{}
	g.Expect(rr.Client.Get(ctx, client.ObjectKey{Name: dspaAuthDelegationPrefix + "dspa-uid"}, binding)).To(Succeed())
	g.Expect(binding.Labels).To(HaveKeyWithValue(dspaAuthDelegationLabel, "dspa-uid"))
	g.Expect(binding.RoleRef).To(Equal(dspaAuthDelegatorRole))
	g.Expect(binding.Subjects).To(Equal(wanted.subjects))
	// The fallback binding must be managed: the cleanup path only sees
	// bindings controlled by the component instance.
	g.Expect(metav1.IsControlledBy(binding, rr.Instance)).To(BeTrue())
	var bindings rbacv1.ClusterRoleBindingList
	g.Expect(rr.Client.List(ctx, &bindings)).To(Succeed())
	g.Expect(bindings.Items).To(HaveLen(1), "the too-long legacy name must not also be created")
}

func TestDSPAGrantSkipsReclaimingFinalizerBearingBindings(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	subjects := []rbacv1.Subject{{
		Kind: rbacv1.ServiceAccountKind, Name: dspoServiceAccount, Namespace: applicationsNamespace,
	}}
	// A hostile or stale binding at the conventional name: ownerless, exact
	// subjects, but carrying a finalizer, so adoption would wedge provisioning.
	hostile := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: dspaScopedRoleName, Namespace: firstGrantProject, Finalizers: []string{"example.test/hold"},
		},
		RoleRef:  dspaBindingRoleRef(dspaScopedRoleName),
		Subjects: subjects,
	}
	rr := dspaGrantRequest(t, hostile, grantTestDSPA(firstGrantProject, "sample"))
	rr.DSCI.Spec.ApplicationsNamespace = applicationsNamespace

	g.Expect(configureDSPANamespaceGrants(rr.Client)(ctx, rr)).To(Succeed())

	g.Expect(rr.Client.Get(ctx, client.ObjectKeyFromObject(hostile), hostile)).To(Succeed())
	g.Expect(hostile.OwnerReferences).To(BeEmpty(), "a finalizer-bearing binding must not be adopted")
	g.Expect(hostile.Finalizers).To(ContainElement("example.test/hold"))

	// The managed grant lands on the UID-suffixed fallback name instead.
	var bindings rbacv1.RoleBindingList
	g.Expect(rr.Client.List(ctx, &bindings, client.InNamespace(firstGrantProject))).To(Succeed())
	managed := 0
	for i := range bindings.Items {
		if metav1.IsControlledBy(&bindings.Items[i], rr.Instance) {
			managed++
			g.Expect(bindings.Items[i].Name).To(Equal(dspaScopedRoleName + "-component-uid"))
		}
	}
	g.Expect(managed).To(Equal(1))
}

func TestDSPAGrantWriteFailureDoesNotBlockOtherProjects(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	rr := dspaGrantRequest(t, grantTestDSPA(firstGrantProject, "sample"), grantTestDSPA("second-project", "sample"))
	writer := &rejectRoleBindingCreate{Client: rr.Client}
	rr.Client = writer

	g.Expect(configureDSPANamespaceGrants(writer)(ctx, rr)).To(MatchError(ContainSubstring(firstGrantProject)))

	key := client.ObjectKey{Namespace: "second-project", Name: dspaScopedRoleName}
	g.Expect(rr.Client.Get(ctx, key, &rbacv1.RoleBinding{})).To(Succeed())
}

type rejectRoleBindingCreate struct {
	client.Client
}

func (c *rejectRoleBindingCreate) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if obj.GetNamespace() == firstGrantProject {
		return errors.New("project unavailable")
	}

	return c.Client.Create(ctx, obj, opts...)
}

func TestDSPAGrantCleanupIgnoresLabelDrift(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	grant := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: dspaScopedRoleName, Namespace: "empty-project",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: componentApi.GroupVersion.String(), Kind: "DataSciencePipelines",
				Name: componentApi.DataSciencePipelinesInstanceName, UID: "component-uid", Controller: new(true),
			}},
		},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: dspaScopedRoleName},
	}
	rr := dspaGrantRequest(t, grant)
	g.Expect(configureDSPANamespaceGrants(rr.Client)(ctx, rr)).To(Succeed())
	g.Expect(k8serr.IsNotFound(rr.Client.Get(ctx, client.ObjectKeyFromObject(grant), &rbacv1.RoleBinding{}))).To(BeTrue())
}

func grantTestDSPA(namespace, name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(dspaGVK)
	obj.SetNamespace(namespace)
	obj.SetName(name)
	return obj
}

func dspaGrantRequest(t *testing.T, objects ...client.Object) *types.ReconciliationRequest {
	t.Helper()
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(rbacv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(appsv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(coordinationv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(admissionregistrationv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(componentApi.AddToScheme(scheme)).To(Succeed())
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithIndex(&rbacv1.RoleBinding{}, "metadata.name", func(obj client.Object) []string {
			return []string{obj.GetName()}
		}).
		WithIndex(&corev1.Namespace{}, "status.phase", func(obj client.Object) []string {
			ns, ok := obj.(*corev1.Namespace)
			if !ok {
				return nil
			}
			return []string{string(ns.Status.Phase)}
		}).Build()
	return &types.ReconciliationRequest{
		Client: cli,
		Instance: &componentApi.DataSciencePipelines{ObjectMeta: metav1.ObjectMeta{
			Name: componentApi.DataSciencePipelinesInstanceName, UID: "component-uid",
		}},
		DSCI: &dsciv1.DSCInitialization{Spec: dsciv1.DSCInitializationSpec{ApplicationsNamespace: applicationsNamespace}},
	}
}

func TestDSPAAuthDelegationRecoversUnlabeledFallbackBinding(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	dspa := grantTestDSPA(firstGrantProject, "sample")
	dspa.SetUID("active-dspa")
	wanted := authDelegationForDSPA(firstGrantProject, dspa.GetName())
	unrelated := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: wanted.legacyName}}
	rr := dspaGrantRequest(t, dspa, unrelated)
	reconcile := configureDSPAAuthDelegation(rr.Client)
	key := client.ObjectKey{Name: dspaAuthDelegationPrefix + string(dspa.GetUID())}

	g.Expect(reconcile(ctx, rr)).To(Succeed())
	binding := &rbacv1.ClusterRoleBinding{}
	g.Expect(rr.Client.Get(ctx, key, binding)).To(Succeed())
	delete(binding.Labels, dspaAuthDelegationLabel)
	g.Expect(rr.Client.Update(ctx, binding)).To(Succeed())

	g.Expect(reconcile(ctx, rr)).To(Succeed())
	g.Expect(rr.Client.Get(ctx, key, binding)).To(Succeed())
	g.Expect(binding.Labels).To(HaveKeyWithValue(dspaAuthDelegationLabel, string(dspa.GetUID())))
}

func TestDSPAAuthDelegationRevokesUnlabeledOrphan(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	dspa := grantTestDSPA(firstGrantProject, "sample")
	dspa.SetUID("deleted-dspa")
	rr := dspaGrantRequest(t, dspa)
	reconcile := configureDSPAAuthDelegation(rr.Client)
	key := client.ObjectKey{Name: authDelegationForDSPA(firstGrantProject, dspa.GetName()).legacyName}

	g.Expect(reconcile(ctx, rr)).To(Succeed())
	binding := &rbacv1.ClusterRoleBinding{}
	g.Expect(rr.Client.Get(ctx, key, binding)).To(Succeed())
	delete(binding.Labels, dspaAuthDelegationLabel)
	g.Expect(rr.Client.Update(ctx, binding)).To(Succeed())
	g.Expect(rr.Client.Delete(ctx, dspa)).To(Succeed())

	g.Expect(reconcile(ctx, rr)).To(Succeed())
	g.Expect(rr.Client.Get(ctx, key, binding)).To(Satisfy(k8serr.IsNotFound))
}

func TestDSPAAuthDelegationFollowsDSPA(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	dspa := grantTestDSPA("pipeline-project", "sample")
	dspa.SetUID("test-dspa-uid")
	rr := dspaGrantRequest(t, dspa)

	reconcile := configureDSPAAuthDelegation(rr.Client)
	g.Expect(reconcile(ctx, rr)).To(Succeed())

	var bindings rbacv1.ClusterRoleBindingList
	g.Expect(rr.Client.List(ctx, &bindings)).To(Succeed())
	g.Expect(bindings.Items).To(HaveLen(1))
	binding := &bindings.Items[0]
	g.Expect(binding.RoleRef).To(Equal(rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: "system:auth-delegator"}))
	g.Expect(binding.Subjects).To(ConsistOf(
		rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "pipeline-project", Name: "ds-pipeline-ui-sample"},
		rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "pipeline-project", Name: "ds-pipeline-sample"},
		rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "pipeline-project", Name: "ds-pipeline-metadata-envoy-sample"},
	))
	g.Expect(metav1.IsControlledBy(binding, rr.Instance)).To(BeTrue())

	g.Expect(rr.Client.Delete(ctx, dspa)).To(Succeed())
	g.Expect(reconcile(ctx, rr)).To(Succeed())
	g.Expect(rr.Client.List(ctx, &bindings)).To(Succeed())
	g.Expect(bindings.Items).To(BeEmpty())
}

func TestDSPAAuthDelegationStaysUntilTheLastOperandIsRemoved(t *testing.T) {
	for name, serverName := range map[string]string{
		"existing api server": "ds-pipeline-sample",
		"existing mlmd proxy": "ds-pipeline-metadata-envoy-sample",
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			dspa := grantTestDSPA(firstGrantProject, "sample")
			dspa.SetUID("active-dspa")
			dspa.SetFinalizers([]string{"datasciencepipelinesapplications.opendatahub.io/finalizer"})
			server := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Namespace: dspa.GetNamespace(), Name: serverName,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dspa, dspaGVK)},
			}}
			rr := dspaGrantRequest(t, dspa, server)
			reconcile := configureDSPAAuthDelegation(rr.Client)
			key := client.ObjectKey{Name: "ds-pipeline-ui-auth-delegator-" + dspa.GetNamespace() + "-sample"}

			g.Expect(reconcile(ctx, rr)).To(Succeed())
			g.Expect(unstructured.SetNestedField(dspa.Object, "unsupported", "spec", "dspVersion")).To(Succeed())
			g.Expect(rr.Client.Update(ctx, dspa)).To(Succeed())
			g.Expect(reconcile(ctx, rr)).To(Succeed())
			g.Expect(rr.Client.Get(ctx, key, &rbacv1.ClusterRoleBinding{})).To(Succeed())

			g.Expect(rr.Client.Delete(ctx, server)).To(Succeed())
			g.Expect(reconcile(ctx, rr)).To(Succeed())
			g.Expect(k8serr.IsNotFound(rr.Client.Get(ctx, key, &rbacv1.ClusterRoleBinding{}))).To(BeTrue())
		})
	}
}

func TestDeletingDSPAKeepsAuthDelegationOnlyWhileAnOperandExists(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	dspa := grantTestDSPA(firstGrantProject, "sample")
	dspa.SetUID("deleting-dspa")
	dspa.SetFinalizers([]string{"example.test/other"})
	proxy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: dspa.GetNamespace(), Name: "ds-pipeline-metadata-envoy-sample",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dspa, dspaGVK)},
	}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: proxy.Namespace, Name: "draining-proxy",
			Labels: map[string]string{"dspa": dspa.GetName(), "app": proxy.Name, "component": "data-science-pipelines"},
		},
		Spec:   corev1.PodSpec{ServiceAccountName: proxy.Name},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	unrelated := pod.DeepCopy()
	unrelated.Name = "unrelated"
	unrelated.Spec.ServiceAccountName = "unrelated-account"
	rr := dspaGrantRequest(t, dspa, proxy, pod, unrelated)
	reconcile := configureDSPAAuthDelegation(rr.Client)
	key := client.ObjectKey{Name: authDelegationForDSPA(dspa.GetNamespace(), dspa.GetName()).legacyName}

	g.Expect(reconcile(ctx, rr)).To(Succeed())
	g.Expect(rr.Client.Delete(ctx, dspa)).To(Succeed())
	g.Expect(reconcile(ctx, rr)).To(Succeed())
	g.Expect(rr.Client.Get(ctx, key, &rbacv1.ClusterRoleBinding{})).To(Succeed())

	g.Expect(rr.Client.Delete(ctx, proxy)).To(Succeed())
	g.Expect(reconcile(ctx, rr)).To(Succeed())
	g.Expect(rr.Client.Get(ctx, key, &rbacv1.ClusterRoleBinding{})).To(Succeed())

	g.Expect(rr.Client.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
	pod.Status.Phase = corev1.PodSucceeded
	g.Expect(rr.Client.Status().Update(ctx, pod)).To(Succeed())
	g.Expect(reconcile(ctx, rr)).To(Succeed())
	g.Expect(rr.Client.Get(ctx, key, &rbacv1.ClusterRoleBinding{})).To(Satisfy(k8serr.IsNotFound))
	g.Expect(rr.Client.Get(ctx, client.ObjectKeyFromObject(dspa), dspa)).To(Succeed())
}

func TestDrainingOperandPodDoesNotCreateAuthDelegation(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	dspa := grantTestDSPA(firstGrantProject, "sample")
	dspa.SetUID("deleting-dspa")
	dspa.SetFinalizers([]string{"example.test/other"})
	wanted := authDelegationForDSPA(dspa.GetNamespace(), dspa.GetName())
	account := wanted.subjects[2].Name
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: dspa.GetNamespace(), Name: "draining-proxy",
			Labels: map[string]string{"dspa": dspa.GetName(), "app": account, "component": "data-science-pipelines"},
		},
		Spec:   corev1.PodSpec{ServiceAccountName: account},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	rr := dspaGrantRequest(t, dspa, pod)
	g.Expect(rr.Client.Delete(ctx, dspa)).To(Succeed())

	g.Expect(configureDSPAAuthDelegation(rr.Client)(ctx, rr)).To(Succeed())
	key := client.ObjectKey{Name: wanted.legacyName}
	g.Expect(rr.Client.Get(ctx, key, &rbacv1.ClusterRoleBinding{})).To(Satisfy(k8serr.IsNotFound))
}

type unreadableAPIDeployment struct {
	client.Reader
	key client.ObjectKey
}

func (r *unreadableAPIDeployment) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, deployment := object.(*appsv1.Deployment); deployment && key == r.key {
		return errors.New("deployment read failed")
	}
	return r.Reader.Get(ctx, key, object, opts...)
}

func TestDSPAAuthDelegationContinuesAfterDeploymentReadFails(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	blocked := grantTestDSPA(firstGrantProject, "sample")
	blocked.SetUID("blocked-dspa")
	blocked.SetFinalizers([]string{dspoDSPAFinalizer})
	rr := dspaGrantRequest(t, blocked)
	g.Expect(configureDSPAAuthDelegation(rr.Client)(ctx, rr)).To(Succeed())

	g.Expect(unstructured.SetNestedField(blocked.Object, "unsupported", "spec", "dspVersion")).To(Succeed())
	g.Expect(rr.Client.Update(ctx, blocked)).To(Succeed())
	healthy := grantTestDSPA("healthy-project", "sample")
	healthy.SetUID("healthy-dspa")
	g.Expect(rr.Client.Create(ctx, healthy)).To(Succeed())
	reader := &unreadableAPIDeployment{Reader: rr.Client, key: client.ObjectKey{
		Namespace: firstGrantProject, Name: "ds-pipeline-sample",
	}}
	g.Expect(configureDSPAAuthDelegation(reader)(ctx, rr)).To(MatchError(ContainSubstring("deployment read failed")))

	for _, dspa := range []*unstructured.Unstructured{blocked, healthy} {
		wanted := authDelegationForDSPA(dspa.GetNamespace(), dspa.GetName())
		binding := &rbacv1.ClusterRoleBinding{}
		g.Expect(rr.Client.Get(ctx, client.ObjectKey{Name: wanted.legacyName}, binding)).To(Succeed())
		g.Expect(binding.Subjects).To(Equal(wanted.subjects))
	}
}

func TestDSPAAuthDelegationAdoptsExistingBinding(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	dspa := grantTestDSPA("pipeline-project", "sample")
	dspa.SetUID("test-dspa-uid")
	legacy := legacyAuthBindingFixture("pipeline-project", "sample")
	rr := dspaGrantRequest(t, dspa, legacy)
	reconcile := configureDSPAAuthDelegation(rr.Client)
	g.Expect(reconcile(ctx, rr)).To(Succeed())

	var bindings rbacv1.ClusterRoleBindingList
	g.Expect(rr.Client.List(ctx, &bindings)).To(Succeed())
	g.Expect(bindings.Items).To(HaveLen(1))
	g.Expect(bindings.Items[0].Name).To(Equal(legacy.Name))
	g.Expect(metav1.IsControlledBy(&bindings.Items[0], rr.Instance)).To(BeTrue())

	g.Expect(rr.Client.Delete(ctx, dspa)).To(Succeed())
	g.Expect(reconcile(ctx, rr)).To(Succeed())
	g.Expect(k8serr.IsNotFound(rr.Client.Get(ctx, client.ObjectKeyFromObject(legacy), &rbacv1.ClusterRoleBinding{}))).To(BeTrue())
}

func TestScopedHandoffRemovesOnlyOrphanedLegacyAuthBindings(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	api, quiesce := startDSPAGrantTestController(t, nil)
	const applications = applicationsNamespace
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: applications}})).To(Succeed())
	g.Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "pipeline-project"}})).To(Succeed())
	installDSPATestCRD(t, api)
	instance := &componentApi.DataSciencePipelines{}
	g.Expect(api.Get(ctx, createDSPAGrantTestComponent(t, api), instance)).To(Succeed())
	manager := createScopedManagerForEnvtest(t, api, applications)
	createReadyWebhookEndpoint(t, api, manager)
	rr := &types.ReconciliationRequest{
		Client: api, Instance: instance, Manifests: []types.ManifestInfo{{SourcePath: scopedRHOAIOverlay}},
		DSCI: &dsciv1.DSCInitialization{Spec: dsciv1.DSCInitializationSpec{ApplicationsNamespace: applications}},
	}
	addRenderedDSPO(t, rr, true)
	quiesce()

	active := grantTestDSPA("pipeline-project", "active")
	active.SetUID("active-dspa")
	g.Expect(api.Create(ctx, active)).To(Succeed())
	orphan := legacyAuthBindingFixture("pipeline-project", "gone-dspa")
	activeBinding := legacyAuthBindingFixture("pipeline-project", "active")
	foreign := legacyAuthBindingFixture("pipeline-project", "foreign")
	foreign.Subjects[2].Namespace = "other-project"
	owned := legacyAuthBindingFixture("pipeline-project", "owned")
	owned.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "v1", Kind: "Namespace", Name: "pipeline-project", UID: "foreign-owner",
	}}
	for _, binding := range []*rbacv1.ClusterRoleBinding{orphan, activeBinding, foreign, owned} {
		g.Expect(api.Create(ctx, binding)).To(Succeed())
	}
	getBinding := func(binding *rbacv1.ClusterRoleBinding) error {
		return api.Get(ctx, client.ObjectKeyFromObject(binding), &rbacv1.ClusterRoleBinding{})
	}

	g.Expect(completeScopedDSPORollout(ctx, rr, api, true)).To(Succeed())
	g.Expect(getBinding(orphan)).To(Succeed())
	reportScopedDSPORuntime(t, api, manager)
	roleName := LegacyComponentName + "-manager-role"
	legacyManagerBinding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: roleName + "binding", Finalizers: []string{"test.example/delay-removal"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(instance, componentApi.GroupVersion.WithKind("DataSciencePipelines"))},
		},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: roleName},
	}
	g.Expect(api.Create(ctx, legacyManagerBinding)).To(Succeed())
	g.Expect(completeScopedDSPORollout(ctx, rr, api, true)).To(Succeed())
	g.Expect(getBinding(orphan)).To(Succeed())
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(legacyManagerBinding), legacyManagerBinding)).To(Succeed())
	g.Expect(legacyManagerBinding.DeletionTimestamp.IsZero()).To(BeFalse())
	legacyManagerBinding.Finalizers = nil
	g.Expect(api.Update(ctx, legacyManagerBinding)).To(Succeed())

	g.Expect(completeScopedDSPORollout(ctx, rr, api, true)).To(Succeed())
	g.Expect(k8serr.IsNotFound(getBinding(orphan))).To(BeTrue())
	for _, retained := range []*rbacv1.ClusterRoleBinding{activeBinding, foreign, owned} {
		g.Expect(getBinding(retained)).To(Succeed(), retained.Name)
	}

	// A finalizer-bearing orphan must not receive a Delete request: a blocked
	// deletion would leave it terminating indefinitely.
	held := legacyAuthBindingFixture("pipeline-project", "held-dspa")
	held.Finalizers = []string{"example.test/hold"}
	g.Expect(api.Create(ctx, held)).To(Succeed())
	g.Expect(completeScopedDSPORollout(ctx, rr, api, true)).To(Succeed())
	g.Expect(api.Get(ctx, client.ObjectKeyFromObject(held), held)).To(Succeed())
	g.Expect(held.DeletionTimestamp.IsZero()).To(BeTrue(), "a finalizer-bearing orphan must be retained")
}
func TestLegacyAuthBindingRemovedAfterDeletingDSPAHasDrained(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	dspa := grantTestDSPA(firstGrantProject, "sample")
	dspa.SetUID("deleting-dspa")
	dspa.SetFinalizers([]string{dspoDSPAFinalizer, "example.test/other"})
	legacy := legacyAuthBindingFixture(dspa.GetNamespace(), dspa.GetName())
	account := legacy.Subjects[2].Name
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: dspa.GetNamespace(), Name: "draining-proxy",
			Labels: map[string]string{"dspa": dspa.GetName(), "app": account, "component": "data-science-pipelines"},
		},
		Spec:   corev1.PodSpec{ServiceAccountName: account},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	rr := dspaGrantRequest(t, dspa, legacy, pod)
	key := client.ObjectKeyFromObject(legacy)
	sweep := func() {
		t.Helper()
		g.Expect(removeOrphanedLegacyAuthBindings(ctx, rr, rr.Client)).To(Succeed())
	}
	g.Expect(rr.Client.Delete(ctx, dspa)).To(Succeed())
	g.Expect(rr.Client.Get(ctx, client.ObjectKeyFromObject(dspa), dspa)).To(Succeed())
	dspa.SetFinalizers([]string{"example.test/other"})
	g.Expect(rr.Client.Update(ctx, dspa)).To(Succeed())

	sweep()
	g.Expect(rr.Client.Get(ctx, key, &rbacv1.ClusterRoleBinding{})).To(Succeed())

	g.Expect(rr.Client.Delete(ctx, pod)).To(Succeed())
	sweep()
	g.Expect(rr.Client.Get(ctx, key, &rbacv1.ClusterRoleBinding{})).To(Satisfy(k8serr.IsNotFound))
	g.Expect(rr.Client.Get(ctx, client.ObjectKeyFromObject(dspa), dspa)).To(Succeed())
	g.Expect(dspa.GetFinalizers()).To(ConsistOf("example.test/other"))
}

func legacyAuthBindingFixture(namespace, name string) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "ds-pipeline-ui-auth-delegator-" + namespace + "-" + name,
			Annotations: map[string]string{manifestivalAnnotation: manifestivalMarker},
		},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: gvk.ClusterRole.Kind, Name: "system:auth-delegator"},
		Subjects: []rbacv1.Subject{
			{Kind: rbacv1.ServiceAccountKind, Namespace: namespace, Name: "ds-pipeline-ui-" + name},
			{Kind: rbacv1.ServiceAccountKind, Namespace: namespace, Name: "ds-pipeline-" + name},
			{Kind: rbacv1.ServiceAccountKind, Namespace: namespace, Name: "ds-pipeline-metadata-envoy-" + name},
		},
	}
}

func TestLegacyAuthBindingRetainedWhenDSPAAPIIsUnavailable(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	legacy := legacyAuthBindingFixture("pipeline-project", "sample")
	rr := dspaGrantRequest(t, legacy)
	unavailable := k8serr.NewNotFound(dspaGVK.GroupVersion().WithResource("datasciencepipelinesapplications").GroupResource(), "")
	base, ok := rr.Client.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	reader := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return unavailable
		},
	})

	g.Expect(removeOrphanedLegacyAuthBindings(ctx, rr, reader)).To(MatchError(ContainSubstring(unavailable.Error())))
	g.Expect(rr.Client.Get(ctx, client.ObjectKeyFromObject(legacy), &rbacv1.ClusterRoleBinding{})).To(Succeed())
}

func TestDSPAProjectRolesAllowExpectedDSPAUpdates(t *testing.T) {
	g := NewWithT(t)
	rr := dspaGrantRequest(t)
	g.Expect(addDSPANamespaceRole(t.Context(), rr)).To(Succeed())
	g.Expect(rr.Resources).To(HaveLen(2))
	var role rbacv1.ClusterRole
	g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(rr.Resources[0].Object, &role)).To(Succeed())
	g.Expect(role.Name).To(Equal(dspaScopedRoleName))
	g.Expect(role.Rules).To(ContainElement(rbacv1.PolicyRule{
		APIGroups: []string{dspaGVK.Group},
		Resources: []string{
			"datasciencepipelinesapplications",
			"datasciencepipelinesapplications/finalizers",
			"datasciencepipelinesapplications/status",
		},
		Verbs: []string{"update"},
	}))

	var statusRole rbacv1.ClusterRole
	g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(rr.Resources[1].Object, &statusRole)).To(Succeed())
	g.Expect(statusRole.Name).To(Equal(dspaStatusRoleName))
	g.Expect(statusRole.Rules).To(Equal([]rbacv1.PolicyRule{{
		APIGroups: []string{dspaGVK.Group},
		Resources: []string{"datasciencepipelinesapplications/status"},
		Verbs:     []string{"update"},
	}}))
}
