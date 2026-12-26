package policy

import (
	"context"
	"errors"
	"testing"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func failing(client *fake.Clientset, verb, resource string, err error) {
	client.PrependReactor(verb, resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
		// GetAllNamespacePolicies' cluster-wide lists stay healthy, so only the
		// per-namespace read fails.
		if verb == "list" && a.GetNamespace() == "" {
			return false, nil, nil
		}
		return true, nil, err
	})
}

func TestReadFailuresAreErrors(t *testing.T) {
	ctx := context.Background()
	for _, read := range []struct{ verb, resource string }{
		{"list", "limitranges"}, {"list", "resourcequotas"}, {"get", "namespaces"},
	} {
		for _, cause := range []error{errors.New("denied"), context.DeadlineExceeded} {
			// The namespace has only an annotation, so all three reads happen.
			client := fake.NewSimpleClientset(
				newNamespace("ns1", map[string]string{AnnotationMaxQuota: "1Gi"}),
				newPV("pv1", "ns1", "claim", "2Gi"))
			failing(client, read.verb, read.resource, cause)

			if _, err := GetNamespacePolicy(ctx, client, "ns1"); !errors.Is(err, cause) {
				t.Errorf("%s %s: GetNamespacePolicy err = %v", read.verb, read.resource, err)
			}
			if got, err := GetAllNamespacePolicies(ctx, client); !errors.Is(err, cause) {
				t.Errorf("%s %s: GetAllNamespacePolicies = %v, %v", read.verb, read.resource, got, err)
			}
			if got, err := GetViolations(ctx, client); !errors.Is(err, cause) {
				t.Errorf("%s %s: GetViolations = %v, %v", read.verb, read.resource, got, err)
			}
		}
	}
}

func TestMissingNamespaceIsNotAReadFailure(t *testing.T) {
	client := fake.NewSimpleClientset()
	failing(client, "get", "namespaces", apierrors.NewNotFound(v1.Resource("namespaces"), "gone"))
	p, err := GetNamespacePolicy(context.Background(), client, "gone")
	if err != nil || p.Source != "None" {
		t.Errorf("policy = %+v, %v", p, err)
	}
}
