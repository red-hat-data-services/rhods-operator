package monitoring

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	authenticationv1 "k8s.io/api/authentication/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/cluster/gvk"
	odhtypes "github.com/opendatahub-io/opendatahub-operator/v2/pkg/controller/types"
	"github.com/opendatahub-io/opendatahub-operator/v2/pkg/resources"
)

// addServiceMonitorTokenFileRBAC keeps COO's file-access grant in the
// monitoring namespace. The deploy action applies RBAC before ServiceMonitors.
func addServiceMonitorTokenFileRBAC(ctx context.Context, rr *odhtypes.ReconciliationRequest) error {
	if rr.SkipDeploy {
		return nil
	}

	namespace, err := monitoringNamespace(ctx, rr)
	if err != nil {
		return err
	}
	monitorNames, err := tokenFileMonitorNames(rr.Resources, namespace)
	if err != nil || len(monitorNames) == 0 {
		return err
	}
	if namespace == "" {
		return errors.New("cannot grant ServiceMonitor token-file access without a monitoring namespace")
	}

	review := &authenticationv1.SelfSubjectReview{}
	if err := rr.Client.Create(ctx, review); err != nil {
		return fmt.Errorf("resolving operator identity for COO ServiceMonitor RBAC: %w", err)
	}
	account, isServiceAccount := strings.CutPrefix(review.Status.UserInfo.Username, "system:serviceaccount:")
	if !isServiceAccount {
		// An operator run as a user retains only that user's existing permissions.
		return nil
	}
	accountNamespace, accountName, ok := strings.Cut(account, ":")
	if !ok || accountNamespace == "" || accountName == "" || strings.Contains(accountName, ":") {
		return errors.New("operator identity does not identify a valid service account")
	}

	const (
		roleName  = "odh-platform-coo-metrics-writer"
		group     = "authorization.observability.openshift.io"
		tokenFile = "servicemonitors/bearertokenfile"
	)
	metadata := metav1.ObjectMeta{Name: roleName, Namespace: namespace}
	role := &rbacv1.Role{
		ObjectMeta: metadata,
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{group}, Resources: []string{tokenFile}, Verbs: []string{"create"}},
			{APIGroups: []string{group}, Resources: []string{tokenFile}, Verbs: []string{"update"}, ResourceNames: monitorNames},
		},
	}
	role.SetGroupVersionKind(gvk.Role)
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metadata,
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: roleName},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: accountNamespace, Name: accountName}},
	}
	binding.SetGroupVersionKind(gvk.RoleBinding)

	roleObject, err := resources.ToUnstructured(role)
	if err != nil {
		return err
	}
	bindingObject, err := resources.ToUnstructured(binding)
	if err != nil {
		return err
	}
	rr.Resources = append(rr.Resources, *roleObject, *bindingObject)
	return nil
}

func tokenFileMonitorNames(rendered resources.UnstructuredList, namespace string) ([]string, error) {
	names := sets.New[string]()
	for i := range rendered {
		resource := &rendered[i]
		if resource.GroupVersionKind() != gvk.ServiceMonitor || resource.GetNamespace() != namespace {
			continue
		}
		endpoints, _, err := unstructured.NestedSlice(resource.Object, "spec", "endpoints")
		if err != nil {
			return nil, fmt.Errorf("reading endpoints of ServiceMonitor %s/%s: %w", namespace, resource.GetName(), err)
		}
		if slices.ContainsFunc(endpoints, func(endpoint any) bool {
			fields, _ := endpoint.(map[string]any)
			tokenFile, _ := fields["bearerTokenFile"].(string)
			return tokenFile != ""
		}) {
			names.Insert(resource.GetName())
		}
	}
	return sets.List(names), nil
}
