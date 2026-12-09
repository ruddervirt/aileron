// SPDX-License-Identifier: GPL-3.0-only

package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
)

// TestFindOwnedVMNS_IgnoresSameNameDifferentNamespace guards against a
// regression where recovering a lost Status.BuildID matched on the shared
// LabelBuild value alone (build.Name), which is not unique across tenant
// namespaces. Two VirtualMachineBuild CRs in different namespaces can share
// the same .metadata.name; recovering the wrong one poisons this build's
// status with another build's buildID/VMNS name, and downstream cleanup
// then deletes the unrelated build's resources.
func TestFindOwnedVMNS_IgnoresSameNameDifferentNamespace(t *testing.T) {
	vmBuild := &v1alpha1.VirtualMachineBuild{
		ObjectMeta: metav1.ObjectMeta{Name: testTemplateName, Namespace: thBuildNS},
	}

	otherTeamsVMNS := v1alpha1.VirtualMachineNamespace{
		ObjectMeta: metav1.ObjectMeta{Name: "vm-other-team"},
		Spec: v1alpha1.VirtualMachineNamespaceSpec{
			OwnerRef: &v1alpha1.VirtualMachineNamespaceOwnerRef{
				Kind:      kindVirtualMachineBuild,
				Name:      testTemplateName,
				Namespace: "team-b",
			},
		},
	}
	ownVMNS := v1alpha1.VirtualMachineNamespace{
		ObjectMeta: metav1.ObjectMeta{Name: "vm-team-a"},
		Spec: v1alpha1.VirtualMachineNamespaceSpec{
			OwnerRef: &v1alpha1.VirtualMachineNamespaceOwnerRef{
				Kind:      kindVirtualMachineBuild,
				Name:      testTemplateName,
				Namespace: thBuildNS,
			},
		},
	}

	vmnsList := &v1alpha1.VirtualMachineNamespaceList{Items: []v1alpha1.VirtualMachineNamespace{otherTeamsVMNS, ownVMNS}}

	if got := findOwnedVMNS(vmnsList, vmBuild); got != "vm-team-a" {
		t.Errorf("findOwnedVMNS() = %q, want %q (own VMNS, not the other tenant's)", got, "vm-team-a")
	}
}

// TestFindOwnedVMNS_NoMatch confirms an empty result (not a panic or a
// false match) when no listed VMNS is owned by this build — e.g. nothing
// has been created yet, or every candidate belongs to another tenant.
func TestFindOwnedVMNS_NoMatch(t *testing.T) {
	vmBuild := &v1alpha1.VirtualMachineBuild{
		ObjectMeta: metav1.ObjectMeta{Name: testTemplateName, Namespace: thBuildNS},
	}
	otherTeamsVMNS := v1alpha1.VirtualMachineNamespace{
		ObjectMeta: metav1.ObjectMeta{Name: "vm-other-team"},
		Spec: v1alpha1.VirtualMachineNamespaceSpec{
			OwnerRef: &v1alpha1.VirtualMachineNamespaceOwnerRef{
				Kind:      kindVirtualMachineBuild,
				Name:      testTemplateName,
				Namespace: "team-b",
			},
		},
	}
	vmnsList := &v1alpha1.VirtualMachineNamespaceList{Items: []v1alpha1.VirtualMachineNamespace{otherTeamsVMNS}}

	if got := findOwnedVMNS(vmnsList, vmBuild); got != "" {
		t.Errorf("findOwnedVMNS() = %q, want empty (no VMNS owned by this build)", got)
	}
}
