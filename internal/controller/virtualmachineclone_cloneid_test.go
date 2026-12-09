// SPDX-License-Identifier: GPL-3.0-only

package controller

import (
	"context"
	"testing"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const requestedCloneID = "ns-0123456789abcdef0123456789abcdef"

func specIDClone() *v1alpha1.VirtualMachineClone {
	return &v1alpha1.VirtualMachineClone{
		ObjectMeta: metav1.ObjectMeta{Name: "clone-a", Namespace: "tenant", Finalizers: []string{cloneFinalizerName}},
		Spec:       v1alpha1.VirtualMachineCloneSpec{TemplateName: "tpl", CloneID: requestedCloneID},
		Status:     v1alpha1.VirtualMachineCloneStatus{Phase: v1alpha1.ClonePhasePending},
	}
}

func cloneIDClient(t *testing.T, objs ...client.Object) client.WithWatch {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(expiryScheme(t)).
		WithStatusSubresource(&v1alpha1.VirtualMachineClone{}).
		WithObjects(objs...).Build()
}

func vmnsOwnedByName(name, ns string) *v1alpha1.VirtualMachineNamespace {
	vmns := &v1alpha1.VirtualMachineNamespace{}
	vmns.Name = requestedCloneID
	vmns.Namespace = OperatorNamespace()
	vmns.Spec.OwnerRef = &v1alpha1.VirtualMachineNamespaceOwnerRef{Kind: "VirtualMachineClone", Name: name, Namespace: ns}
	return vmns
}

func runPending(t *testing.T, c client.Client, vmClone *v1alpha1.VirtualMachineClone) *v1alpha1.VirtualMachineClone {
	t.Helper()
	r := &VirtualMachineCloneReconciler{Client: c, APIReader: c}
	if _, err := r.handlePending(context.Background(), vmClone); err != nil {
		t.Fatal(err)
	}
	got := &v1alpha1.VirtualMachineClone{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(vmClone), got); err != nil {
		t.Fatal(err)
	}
	return got
}

func getVMNS(t *testing.T, c client.Client) *v1alpha1.VirtualMachineNamespace {
	t.Helper()
	vmns := &v1alpha1.VirtualMachineNamespace{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: requestedCloneID, Namespace: OperatorNamespace()}, vmns); err != nil {
		t.Fatalf("getting VirtualMachineNamespace: %v", err)
	}
	return vmns
}

func TestHandlePending_UsesSpecCloneID(t *testing.T) {
	vmClone := specIDClone()
	c := cloneIDClient(t, vmClone)

	got := runPending(t, c, vmClone)
	if got.Status.Phase != v1alpha1.ClonePhaseValidating {
		t.Errorf("phase = %s, want Validating", got.Status.Phase)
	}
	if got.Status.CloneID != requestedCloneID {
		t.Errorf("status.cloneID = %q, want %q", got.Status.CloneID, requestedCloneID)
	}
	if !vmnsOwnedBy(getVMNS(t, c), vmClone) {
		t.Error("created VirtualMachineNamespace is not owned by the clone")
	}
}

func TestHandlePending_SpecCloneIDRetryWithOwnVMNS(t *testing.T) {
	vmClone := specIDClone()
	c := cloneIDClient(t, vmClone, vmnsOwnedByName("clone-a", "tenant"))

	got := runPending(t, c, vmClone)
	if got.Status.Phase != v1alpha1.ClonePhaseValidating {
		t.Errorf("phase = %s, want Validating", got.Status.Phase)
	}
	if got.Status.CloneID != requestedCloneID {
		t.Errorf("status.cloneID = %q, want %q", got.Status.CloneID, requestedCloneID)
	}
}

func TestHandlePending_SpecCloneIDOwnedByAnotherClone(t *testing.T) {
	vmClone := specIDClone()
	c := cloneIDClient(t, vmClone, vmnsOwnedByName("clone-b", "tenant"))

	got := runPending(t, c, vmClone)
	if got.Status.Phase != v1alpha1.ClonePhaseFailed {
		t.Errorf("phase = %s, want Failed", got.Status.Phase)
	}
	want := "VirtualMachineNamespace " + requestedCloneID + " is owned by another resource"
	if got.Status.Message != want {
		t.Errorf("message = %q, want %q", got.Status.Message, want)
	}
	if got.Status.CloneID != "" {
		t.Errorf("status.cloneID = %q, want empty", got.Status.CloneID)
	}
	if ref := getVMNS(t, c).Spec.OwnerRef; ref == nil || ref.Name != "clone-b" {
		t.Errorf("VirtualMachineNamespace owner changed: %+v", ref)
	}
}

// A deletion before status.cloneID is written finds the record by spec.cloneID
// and deletes it only when this clone owns it.
func TestHandleDeletion_SpecCloneIDOnlyDeletesOwnedVMNS(t *testing.T) {
	for _, tc := range []struct {
		owner      string
		wantExists bool
	}{{"clone-a", false}, {"clone-b", true}} {
		vmClone := specIDClone()
		now := metav1.Now()
		vmClone.DeletionTimestamp = &now
		c := cloneIDClient(t, vmClone, vmnsOwnedByName(tc.owner, "tenant"))
		r := &VirtualMachineCloneReconciler{Client: c, APIReader: c}
		if _, err := r.handleDeletion(context.Background(), vmClone); err != nil {
			t.Fatalf("owner %s: %v", tc.owner, err)
		}
		err := c.Get(context.Background(), types.NamespacedName{Name: requestedCloneID, Namespace: OperatorNamespace()}, &v1alpha1.VirtualMachineNamespace{})
		if exists := err == nil; exists != tc.wantExists {
			t.Errorf("owner %s: record exists = %v, want %v (err %v)", tc.owner, exists, tc.wantExists, err)
		}
		got := &v1alpha1.VirtualMachineClone{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(vmClone), got); err == nil && controllerutil.ContainsFinalizer(got, cloneFinalizerName) {
			t.Errorf("owner %s: finalizer not removed", tc.owner)
		}
	}
}
