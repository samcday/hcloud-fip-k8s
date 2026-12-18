package fipassign

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestNodeChanged(t *testing.T) {
	node := func(mutate func(*corev1.Node)) *corev1.Node {
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: map[string]string{"a": "b"}},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			}},
		}
		if mutate != nil {
			mutate(n)
		}
		return n
	}
	cases := map[string]struct {
		mutate func(*corev1.Node)
		want   bool
	}{
		"heartbeat":     {func(n *corev1.Node) { n.Status.Conditions[0].LastHeartbeatTime = metav1.Now() }, false},
		"annotation":    {func(n *corev1.Node) { n.Annotations = map[string]string{"x": "y"} }, false},
		"label":         {func(n *corev1.Node) { n.Labels["c"] = "d" }, true},
		"unschedulable": {func(n *corev1.Node) { n.Spec.Unschedulable = true }, true},
		"not ready":     {func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionUnknown }, true},
		"provider id":   {func(n *corev1.Node) { n.Spec.ProviderID = "hcloud://1" }, true},
	}
	for name, c := range cases {
		got := nodeChanged.Update(event.UpdateEvent{ObjectOld: node(nil), ObjectNew: node(c.mutate)})
		if got != c.want {
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
}
