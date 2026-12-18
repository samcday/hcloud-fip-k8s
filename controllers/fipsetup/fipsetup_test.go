package fipsetup

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// A Node that was set up in an earlier boot must get a fresh setup Job, not a pass from the old finished one.
func TestSetupRunsAgainAfterReboot(t *testing.T) {
	const label, annotation, ns, fip = "fip", "example.com/fip", "ns", "1.1.1.1"
	ctx := context.Background()

	r := &Reconciler{}
	r.FloatingIP.Label, r.FloatingIP.SetupAnnotation, r.FloatingIP.JobNamespace = label, annotation, ns
	r.FloatingIP.SetupJob.Template.Spec.Containers = []corev1.Container{{Name: "setup"}}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "a",
			Labels:      map[string]string{label: fip},
			Annotations: map[string]string{annotation: fip, r.bootAnnotation(): "boot-1"},
		},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: "boot-2"}},
	}
	jobKey := types.NamespacedName{Namespace: ns, Name: r.getJobName("setup", fip, node)}
	if strings.Contains(jobKey.Name, ".") {
		t.Fatalf("job name %q contains a dot", jobKey.Name)
	}
	oldJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: jobKey.Name, Annotations: map[string]string{r.bootAnnotation(): "boot-1"}},
		Status:     batchv1.JobStatus{Succeeded: 1},
	}
	r.Client = fake.NewClientBuilder().WithObjects(node, oldJob).Build()

	reconcileNode := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(node)}); err != nil {
			t.Fatal(err)
		}
	}

	// Drops the annotation, deletes the stale Job, creates a new one.
	for i := 0; i < 3; i++ {
		reconcileNode()
	}
	var job batchv1.Job
	if err := r.Get(ctx, jobKey, &job); err != nil {
		t.Fatal(err)
	}
	if got := job.Annotations[r.bootAnnotation()]; got != "boot-2" {
		t.Fatalf("setup Job boot ID: got %q, want boot-2", got)
	}
	var got corev1.Node
	if err := r.Get(ctx, client.ObjectKeyFromObject(node), &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Annotations[annotation]; ok {
		t.Fatal("Node must not be marked as set up before the new Job succeeded")
	}
	if n := len(r.FloatingIP.SetupJob.Template.Spec.Containers[0].Env); n != 0 {
		t.Fatalf("creating a Job added %d env vars to the shared config", n)
	}

	job.Status.Succeeded = 1
	if err := r.Status().Update(ctx, &job); err != nil {
		t.Fatal(err)
	}
	reconcileNode()
	if err := r.Get(ctx, client.ObjectKeyFromObject(node), &got); err != nil {
		t.Fatal(err)
	}
	if got.Annotations[annotation] != fip || got.Annotations[r.bootAnnotation()] != "boot-2" {
		t.Fatalf("Node annotations after setup: %v", got.Annotations)
	}

	// Steady state: nothing left to do.
	reconcileNode()
	if err := r.Get(ctx, jobKey, &job); err != nil {
		t.Fatal(err)
	}
}
