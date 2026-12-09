// SPDX-License-Identifier: GPL-3.0-only

package clone

import (
	"context"
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	pendingPVCName = "ns-abc123-exam-rootdisk"
	pendingPVCUID  = types.UID("pvc-uid-1")
)

// pendingPVCFixture returns a fake client holding a ready snapshot and a Pending
// clone PVC created `age` ago, plus the given events, indexed like the manager cache.
func pendingPVCFixture(t *testing.T, age time.Duration, events ...*corev1.Event) (*VolumeManager, *v1alpha1.CloneVolumeStatus) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:              pendingPVCName,
			Namespace:         cloneTestNS,
			UID:               pendingPVCUID,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
	}
	objs := make([]client.Object, 0, 2+len(events))
	objs = append(objs, pvc, readySnapshot("snap-rootdisk"))
	for _, ev := range events {
		objs = append(objs, ev)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(objs...).
		WithIndex(&corev1.Event{}, EventInvolvedObjectNameField, IndexEventByInvolvedObjectName).
		Build()

	state := &v1alpha1.CloneVolumeStatus{
		VolumeName:                testRootDisk,
		SourceVMShortName:         "exam",
		PersistentVolumeClaimName: pendingPVCName,
		SnapshotName:              testSnapRootDisk,
	}
	return &VolumeManager{Client: c}, state
}

var eventSeq int

// pvcEvent builds an event on the fixture PVC that first happened `ago` in the past.
func pvcEvent(reason, msg string, ago time.Duration, uid types.UID) *corev1.Event {
	eventSeq++
	at := metav1.NewTime(time.Now().Add(-ago))
	return &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pendingPVCName + "." + reason + "." + string(rune('a'+eventSeq)),
			Namespace: cloneTestNS,
		},
		InvolvedObject: corev1.ObjectReference{
			Kind: "PersistentVolumeClaim", Name: pendingPVCName, Namespace: cloneTestNS, UID: uid,
		},
		Reason:         reason,
		Message:        msg,
		FirstTimestamp: at,
		LastTimestamp:  at,
	}
}

func ensurePending(t *testing.T, vm *VolumeManager, state *v1alpha1.CloneVolumeStatus) (bool, error) {
	t.Helper()
	return vm.EnsureClonePVC(context.Background(), "ns-abc123", state, cloneTestNS, nil, nil)
}

// A PVC that waited in the provisioner's queue longer than the old 5-minute limit,
// and is now being provisioned, must not fail the clone. Once Bound, it is ready.
func TestPendingPVC_QueueWaitDoesNotFail(t *testing.T) {
	vm, state := pendingPVCFixture(t, 8*time.Minute,
		pvcEvent("ExternalProvisioning", "Waiting for a volume to be created by the external provisioner", 8*time.Minute, pendingPVCUID),
		pvcEvent("Provisioning", "External provisioner is provisioning volume for claim", 90*time.Second, pendingPVCUID),
	)

	ready, err := ensurePending(t, vm, state)
	if err != nil {
		t.Fatalf("healthy PVC after a long queue wait failed the clone: %v", err)
	}
	if ready {
		t.Fatal("Pending PVC reported ready")
	}
	if !strings.Contains(state.Message, "provisioning") {
		t.Errorf("state.Message = %q, want a provisioning-in-progress message", state.Message)
	}

	// The provisioner finishes: the PVC binds and the volume is ready.
	pvc := &corev1.PersistentVolumeClaim{}
	if err := vm.Client.Get(context.Background(), types.NamespacedName{Name: pendingPVCName, Namespace: cloneTestNS}, pvc); err != nil {
		t.Fatal(err)
	}
	pvc.Status.Phase = corev1.ClaimBound
	if err := vm.Client.Status().Update(context.Background(), pvc); err != nil {
		t.Fatal(err)
	}
	ready, err = ensurePending(t, vm, state)
	if err != nil || !ready {
		t.Fatalf("bound PVC: ready=%v err=%v, want ready", ready, err)
	}
	if state.Phase != v1alpha1.CloneVolumePhasePVCBound {
		t.Errorf("state.Phase = %s, want PVCBound", state.Phase)
	}
}

// A PVC still waiting for the provisioner, within the start limit, keeps waiting.
func TestPendingPVC_WaitingForStartWithinLimit(t *testing.T) {
	vm, state := pendingPVCFixture(t, 8*time.Minute)
	ready, err := ensurePending(t, vm, state)
	if err != nil || ready {
		t.Fatalf("ready=%v err=%v, want not ready and no error", ready, err)
	}
	if !strings.Contains(state.Message, "waiting for the storage provisioner") {
		t.Errorf("state.Message = %q, want a waiting-for-provisioner message", state.Message)
	}
}

// A PVC that the provisioner never picks up fails after the start limit, and the
// message names the PVC and the volume.
func TestPendingPVC_NeverStartedFails(t *testing.T) {
	vm, state := pendingPVCFixture(t, 11*time.Minute)
	_, err := ensurePending(t, vm, state)
	assertPVCFailure(t, err, "did not start within 10m0s")
}

// A configured start limit replaces the default.
func TestPendingPVC_StartTimeoutConfigurable(t *testing.T) {
	vm, state := pendingPVCFixture(t, 11*time.Minute)
	vm.Timeouts.Start = 30 * time.Minute
	if _, err := ensurePending(t, vm, state); err != nil {
		t.Fatalf("PVC failed before the configured 30m start limit: %v", err)
	}
}

// A PVC the provisioner started on but never binds fails after the provision limit,
// and the message includes the provisioner's last error.
func TestPendingPVC_ProvisioningTooLongFails(t *testing.T) {
	vm, state := pendingPVCFixture(t, 12*time.Minute,
		pvcEvent("Provisioning", "External provisioner is provisioning volume for claim", 11*time.Minute, pendingPVCUID),
		pvcEvent("ProvisioningFailed", "rpc error: code = Aborted desc = an operation with the given Volume ID already exists", time.Minute, pendingPVCUID),
	)
	_, err := ensurePending(t, vm, state)
	assertPVCFailure(t, err, "still Pending 10m0s after the storage provisioner started")
	if !strings.Contains(err.Error(), "code = Aborted") {
		t.Errorf("error %q does not include the provisioner's last error", err)
	}
}

// A transient ProvisioningFailed (the provisioner retries) does not fail the clone.
func TestPendingPVC_TransientErrorKeepsWaiting(t *testing.T) {
	vm, state := pendingPVCFixture(t, 3*time.Minute,
		pvcEvent("Provisioning", "External provisioner is provisioning volume for claim", 2*time.Minute, pendingPVCUID),
		pvcEvent("ProvisioningFailed", "rpc error: code = DeadlineExceeded desc = context deadline exceeded", time.Minute, pendingPVCUID),
	)
	if _, err := ensurePending(t, vm, state); err != nil {
		t.Fatalf("transient provisioning error failed the clone: %v", err)
	}
}

// A permanent ProvisioningFailed fails the clone at once, long before any limit.
func TestPendingPVC_PermanentErrorFailsFast(t *testing.T) {
	cases := map[string]string{
		"invalid argument":  "rpc error: code = InvalidArgument desc = invalid volume size",
		"missing class":     `storageclass.storage.k8s.io "rook-ceph-block" not found`,
		"snapshot too big":  "requested volume size 10737418240 is less than the size 39728447488 for the source snapshot snap-rootdisk",
		"unimplemented rpc": "rpc error: code = Unimplemented desc = clone from snapshot not supported",
	}
	for name, msg := range cases {
		t.Run(name, func(t *testing.T) {
			vm, state := pendingPVCFixture(t, 20*time.Second,
				pvcEvent("ProvisioningFailed", msg, 10*time.Second, pendingPVCUID))
			_, err := ensurePending(t, vm, state)
			assertPVCFailure(t, err, "failed to provision")
			if !strings.Contains(err.Error(), msg) {
				t.Errorf("error %q does not include the provisioner message", err)
			}
		})
	}
}

// Events of an earlier PVC with the same name (different UID) are ignored.
func TestPendingPVC_IgnoresEventsOfOldPVC(t *testing.T) {
	vm, state := pendingPVCFixture(t, time.Minute,
		pvcEvent("ProvisioningFailed", "rpc error: code = InvalidArgument desc = old", 30*time.Minute, "old-uid"),
		pvcEvent("Provisioning", "External provisioner is provisioning volume for claim", 30*time.Minute, "old-uid"),
	)
	if _, err := ensurePending(t, vm, state); err != nil {
		t.Fatalf("events of a previous PVC failed the clone: %v", err)
	}
	if !strings.Contains(state.Message, "waiting for the storage provisioner") {
		t.Errorf("state.Message = %q, want waiting (old Provisioning event ignored)", state.Message)
	}
}

func assertPVCFailure(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected the clone volume to fail, got nil")
	}
	if !IsSnapshotUnusable(err) {
		t.Fatalf("error = %v, want ErrSnapshotUnusable", err)
	}
	for _, s := range []string{pendingPVCName, "volume rootdisk", want} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q does not contain %q", err, s)
		}
	}
}
