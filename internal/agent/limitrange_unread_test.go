package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/quotapolicy"
)

// limitRangeCondition is the policy's LimitRangeConflict as "status reason".
func (h *policyHarness) limitRangeCondition(t *testing.T) string {
	t.Helper()
	got, err := h.dyn.Resource(quotapolicy.GroupVersionResource).Namespace("default").Get(context.Background(), "cap", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	conditions, _, _ := unstructured.NestedSlice(got.Object, "status", "conditions")
	for _, c := range conditions {
		if m := c.(map[string]interface{}); m["type"] == v1alpha1.ConditionLimitRangeConflict {
			return m["status"].(string) + " " + m["reason"].(string)
		}
	}
	return "absent"
}

func (h *policyHarness) addLimitRange(t *testing.T, limit string) {
	t.Helper()
	lr := &v1.LimitRange{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "lr"},
		Spec: v1.LimitRangeSpec{Limits: []v1.LimitRangeItem{{Type: v1.LimitTypePersistentVolumeClaim,
			Max: v1.ResourceList{v1.ResourceStorage: resource.MustParse(limit)}}}}}
	if _, err := h.client.CoreV1().LimitRanges("default").Create(context.Background(), lr, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (h *policyHarness) failRead(resourceName string, fail *bool) {
	h.client.PrependReactor("list", resourceName, func(k8stesting.Action) (bool, runtime.Object, error) {
		if *fail {
			return true, nil, context.DeadlineExceeded
		}
		return false, nil, nil
	})
}

func TestUnreadLimitRangeKeepsTheCondition(t *testing.T) {
	const conflict = "True " + v1alpha1.ReasonExceedsLimitRangeMax
	const none = "False " + v1alpha1.ReasonNoLimitRange
	var logged bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(before)

	for name, tc := range map[string]struct {
		limitRange bool
		want       string
	}{"conflict is not cleared": {true, conflict}, "no conflict is not set": {false, none}} {
		h := newPolicyHarness(t, maxPolicy(oneGi))
		var fail bool
		h.failRead("limitranges", &fail)
		if tc.limitRange {
			h.addLimitRange(t, "512Mi")
		}
		h.sync(t)
		if got := h.limitRangeCondition(t); got != tc.want {
			t.Fatalf("%s: before = %s", name, got)
		}
		if !tc.limitRange {
			h.addLimitRange(t, "512Mi") // appears while it cannot be read
		}
		fail = true
		logged.Reset()
		writes := h.statusWrites()
		h.sync(t)
		if got := h.limitRangeCondition(t); got != tc.want {
			t.Errorf("%s: during the failure = %s", name, got)
		}
		if h.statusWrites() == writes {
			t.Errorf("%s: the rest of the status was not written", name)
		}
		if !strings.Contains(logged.String(), "LimitRangeConflict") {
			t.Errorf("%s: not logged: %s", name, logged.String())
		}
		fail = false
		h.sync(t)
		if got := h.limitRangeCondition(t); got != conflict {
			t.Errorf("%s: after recovery = %s", name, got)
		}
	}
}

func TestUnreadLimitRangeAtFirstSightSetsNoCondition(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	fail := true
	h.failRead("limitranges", &fail)
	h.sync(t)
	if got := h.limitRangeCondition(t); got != "absent" {
		t.Errorf("condition = %s", got)
	}
}

// The LimitRange was read; another read failing must not drop it.
func TestReadLimitRangeSurvivesAnotherReadFailing(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.addLimitRange(t, "512Mi")
	h.client.PrependReactor("list", "resourcequotas", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("denied")
	})
	h.sync(t)
	if got := h.limitRangeCondition(t); got != "True "+v1alpha1.ReasonExceedsLimitRangeMax {
		t.Errorf("condition = %s", got)
	}
}
