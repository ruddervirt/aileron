// SPDX-License-Identifier: GPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const queueTestNS = "ruddervirt-system"

func queuedClone(name string, queuedAt time.Time) *v1alpha1.VirtualMachineClone {
	at := metav1.NewTime(queuedAt)
	return &v1alpha1.VirtualMachineClone{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: queueTestNS,
			Finalizers: []string{cloneFinalizerName},
		},
		Spec: v1alpha1.VirtualMachineCloneSpec{Timeout: &metav1.Duration{Duration: 15 * time.Minute}},
		Status: v1alpha1.VirtualMachineCloneStatus{
			Phase:     v1alpha1.ClonePhaseQueued,
			StartTime: &at,
			QueuedAt:  &at,
		},
	}
}

func newQueueReconciler(t *testing.T, limit int, objs ...client.Object) *VirtualMachineCloneReconciler {
	t.Helper()
	c := fake.NewClientBuilder().
		WithScheme(expiryScheme(t)).
		WithStatusSubresource(&v1alpha1.VirtualMachineClone{}).
		WithObjects(objs...).
		Build()
	return &VirtualMachineCloneReconciler{Client: c, MaxConcurrentProvisioning: limit}
}

func getClone(t *testing.T, c client.Client, name string) *v1alpha1.VirtualMachineClone {
	t.Helper()
	got := &v1alpha1.VirtualMachineClone{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: queueTestNS}, got); err != nil {
		t.Fatal(err)
	}
	return got
}

func reconcileClone(t *testing.T, r *VirtualMachineCloneReconciler, name string) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: queueTestNS}})
	if err != nil {
		t.Fatalf("reconcile %s: %v", name, err)
	}
	return res
}

func countPhase(t *testing.T, c client.Client, phase v1alpha1.ClonePhase) int {
	t.Helper()
	list := &v1alpha1.VirtualMachineCloneList{}
	if err := c.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, item := range list.Items {
		if item.Status.Phase == phase {
			n++
		}
	}
	return n
}

// With a limit of N and M > N queued clones, no more than N provision at once,
// admission is FIFO, and all M are admitted as slots free up.
func TestCloneQueue_LimitsConcurrentProvisioning(t *testing.T) {
	const limit, total = 2, 5
	base := time.Now().Add(-time.Minute)
	objs := make([]client.Object, 0, total)
	names := make([]string, 0, total)
	for i := range total {
		name := fmt.Sprintf("clone-%d", i)
		names = append(names, name)
		objs = append(objs, queuedClone(name, base.Add(time.Duration(i)*time.Second)))
	}
	r := newQueueReconciler(t, limit, objs...)
	ctx := context.Background()

	admittedOrder := []string{}
	admittedRound := map[string]int{}
	for round := 0; len(admittedOrder) < total; round++ {
		if round > total*2 {
			t.Fatalf("queue did not drain; admitted %v", admittedOrder)
		}
		// Reconcile every clone (newest first, so FIFO cannot come from call order).
		for i := total - 1; i >= 0; i-- {
			if getClone(t, r.Client, names[i]).Status.Phase != v1alpha1.ClonePhaseQueued {
				continue
			}
			res := reconcileClone(t, r, names[i])
			got := getClone(t, r.Client, names[i])
			switch got.Status.Phase {
			case v1alpha1.ClonePhaseVolumeProvisioning:
				admittedOrder = append(admittedOrder, names[i])
				admittedRound[names[i]] = round
				if got.Status.QueueWait == nil {
					t.Errorf("%s admitted without status.queueWait", names[i])
				}
			case v1alpha1.ClonePhaseQueued:
				if res.RequeueAfter == 0 {
					t.Errorf("%s still queued but not requeued", names[i])
				}
				if !strings.Contains(got.Status.Message, "queued: waiting for a volume provisioning slot (position ") {
					t.Errorf("%s queued message = %q", names[i], got.Status.Message)
				}
			default:
				t.Fatalf("%s moved to unexpected phase %s", names[i], got.Status.Phase)
			}
			if n := countPhase(t, r.Client, v1alpha1.ClonePhaseVolumeProvisioning); n > limit {
				t.Fatalf("%d clones provisioning at once, limit %d", n, limit)
			}
		}
		// Every provisioning clone finishes its volumes and frees its slot.
		list := &v1alpha1.VirtualMachineCloneList{}
		if err := r.Client.List(ctx, list); err != nil {
			t.Fatal(err)
		}
		for i := range list.Items {
			item := &list.Items[i]
			if item.Status.Phase == v1alpha1.ClonePhaseVolumeProvisioning {
				item.Status.Phase = v1alpha1.ClonePhaseNetworking
				if err := r.Client.Status().Update(ctx, item); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	// FIFO: the i-th oldest clone is admitted in round i/limit, whatever the
	// order in which the clones were reconciled.
	for i, name := range names {
		if admittedRound[name] != i/limit {
			t.Fatalf("%s admitted in round %d, want %d (rounds %v)", name, admittedRound[name], i/limit, admittedRound)
		}
	}
}

// A queued clone's position counts only the clones ahead of it.
func TestCloneQueue_ReportsPosition(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	busy := queuedClone("busy", base)
	busy.Status.Phase = v1alpha1.ClonePhaseVolumeProvisioning
	r := newQueueReconciler(t, 1, busy, queuedClone("first", base.Add(time.Second)), queuedClone("second", base.Add(2*time.Second)))

	reconcileClone(t, r, "second")
	got := getClone(t, r.Client, "second")
	want := "queued: waiting for a volume provisioning slot (position 2, 1 of 1 slots in use)"
	if got.Status.Phase != v1alpha1.ClonePhaseQueued || got.Status.Message != want {
		t.Fatalf("phase=%s message=%q, want Queued %q", got.Status.Phase, got.Status.Message, want)
	}
}

// Time spent queued does not count against spec.timeout, while queued or after.
func TestCloneQueue_QueueWaitExcludedFromTimeout(t *testing.T) {
	longAgo := time.Now().Add(-time.Hour)
	busy := queuedClone("busy", longAgo)
	busy.Status.Phase = v1alpha1.ClonePhaseVolumeProvisioning
	waiting := queuedClone("waiting", longAgo)
	r := newQueueReconciler(t, 1, busy, waiting)

	reconcileClone(t, r, "waiting")
	if got := getClone(t, r.Client, "waiting"); got.Status.Phase != v1alpha1.ClonePhaseQueued {
		t.Fatalf("clone queued for 1h moved to %s (%s), want still Queued", got.Status.Phase, got.Status.Message)
	}

	// Admitted after 1h in the queue: the 15m timeout starts at admission.
	got := getClone(t, r.Client, "busy")
	got.Status.Phase = v1alpha1.ClonePhaseNetworking
	if err := r.Client.Status().Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	reconcileClone(t, r, "waiting")
	admitted := getClone(t, r.Client, "waiting")
	if admitted.Status.Phase != v1alpha1.ClonePhaseVolumeProvisioning {
		t.Fatalf("phase = %s, want VolumeProvisioning", admitted.Status.Phase)
	}
	if admitted.Status.QueueWait == nil || admitted.Status.QueueWait.Duration < 59*time.Minute {
		t.Fatalf("queueWait = %v, want about 1h", admitted.Status.QueueWait)
	}
}

// A clone over its timeout outside the queue still fails, and while provisioning
// volumes the message names the volumes and PVCs it waited for.
func TestCloneTimeout_NamesPendingVolumes(t *testing.T) {
	vmClone := queuedClone("slow", time.Now().Add(-20*time.Minute))
	vmClone.Status.Phase = v1alpha1.ClonePhaseVolumeProvisioning
	vmClone.Status.QueueWait = &metav1.Duration{Duration: time.Minute}
	vmClone.Status.VolumeStates = []v1alpha1.CloneVolumeStatus{
		{VolumeName: testRootDisk, PersistentVolumeClaimName: "ns-x-exam-rootdisk", Message: "storage provisioner is provisioning the volume"},
		{VolumeName: "efivars", PersistentVolumeClaimName: "ns-x-exam-efivars", Phase: v1alpha1.CloneVolumePhasePVCBound},
	}
	r := newQueueReconciler(t, 1, vmClone)

	reconcileClone(t, r, "slow")
	got := getClone(t, r.Client, "slow")
	if got.Status.Phase != v1alpha1.ClonePhaseFailed {
		t.Fatalf("phase = %s, want Failed", got.Status.Phase)
	}
	for _, s := range []string{"clone timed out after 15m0s", "volume rootdisk (PVC ns-x-exam-rootdisk)"} {
		if !strings.Contains(got.Status.Message, s) {
			t.Errorf("message %q does not contain %q", got.Status.Message, s)
		}
	}
	if strings.Contains(got.Status.Message, "efivars") {
		t.Errorf("message %q names a bound volume", got.Status.Message)
	}
}

// With no limit, snapshot selection goes straight to VolumeProvisioning.
func TestCloneQueue_UnlimitedSkipsQueue(t *testing.T) {
	vmClone := queuedClone("free", time.Now())
	r := newQueueReconciler(t, 0, vmClone)
	reconcileClone(t, r, "free")
	if got := getClone(t, r.Client, "free"); got.Status.Phase != v1alpha1.ClonePhaseVolumeProvisioning {
		t.Fatalf("phase = %s, want VolumeProvisioning with no limit", got.Status.Phase)
	}
}

// staleListClient serves List from a frozen copy, like a cache that has not yet
// seen recent status writes.
type staleListClient struct {
	client.Client
	frozen *v1alpha1.VirtualMachineCloneList
}

func (s *staleListClient) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	s.frozen.DeepCopyInto(list.(*v1alpha1.VirtualMachineCloneList))
	return nil
}

// A cache that still shows an admitted clone as Queued must not let the next
// clone take the same slot.
func TestCloneQueue_StaleCacheDoesNotOverAdmit(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	r := newQueueReconciler(t, 1, queuedClone("a", base), queuedClone("b", base.Add(time.Second)))
	frozen := &v1alpha1.VirtualMachineCloneList{}
	if err := r.Client.List(context.Background(), frozen); err != nil {
		t.Fatal(err)
	}
	live := r.Client
	r.Client = &staleListClient{Client: live, frozen: frozen}

	reconcileClone(t, r, "a")
	reconcileClone(t, r, "b")
	if n := countPhase(t, live, v1alpha1.ClonePhaseVolumeProvisioning); n != 1 {
		t.Fatalf("%d clones provisioning with limit 1 and a stale cache", n)
	}
	if got := getClone(t, live, "b"); got.Status.Phase != v1alpha1.ClonePhaseQueued {
		t.Fatalf("b phase = %s, want Queued", got.Status.Phase)
	}
}
