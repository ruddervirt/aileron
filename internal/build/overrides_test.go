// SPDX-License-Identifier: GPL-3.0-only

package build

import (
	"reflect"
	"testing"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
)

func TestEffectiveSubnetUnmanaged(t *testing.T) {
	build := func(overrides *v1alpha1.BuildOverrides) *v1alpha1.VirtualMachineBuild {
		return &v1alpha1.VirtualMachineBuild{
			Spec: v1alpha1.VirtualMachineBuildSpec{
				Network: &v1alpha1.Network{
					Subnets: []v1alpha1.Subnet{
						{Name: testSubnetLAN, CIDR: testLANCIDR, Unmanaged: true},
						{Name: testSubnetMgmt, CIDR: testSubnetCIDR},
					},
				},
				BuildOverrides: overrides,
			},
		}
	}

	tests := []struct {
		name      string
		subnet    string
		overrides *v1alpha1.BuildOverrides
		want      bool
	}{
		{name: "base unmanaged, no override", subnet: testSubnetLAN, want: true},
		{name: "base managed, no override", subnet: testSubnetMgmt, want: false},
		{
			name:      "override unmanaged->managed for build",
			subnet:    testSubnetLAN,
			overrides: &v1alpha1.BuildOverrides{Subnets: []v1alpha1.SubnetOverride{{Name: testSubnetLAN, Unmanaged: new(false)}}},
			want:      false,
		},
		{
			name:      "override for a different subnet leaves base",
			subnet:    testSubnetLAN,
			overrides: &v1alpha1.BuildOverrides{Subnets: []v1alpha1.SubnetOverride{{Name: testSubnetMgmt, Unmanaged: new(true)}}},
			want:      true,
		},
		{
			name:      "override with nil unmanaged leaves base",
			subnet:    testSubnetLAN,
			overrides: &v1alpha1.BuildOverrides{Subnets: []v1alpha1.SubnetOverride{{Name: testSubnetLAN}}},
			want:      true,
		},
		{
			name:      "override can also force managed->unmanaged",
			subnet:    testSubnetMgmt,
			overrides: &v1alpha1.BuildOverrides{Subnets: []v1alpha1.SubnetOverride{{Name: testSubnetMgmt, Unmanaged: new(true)}}},
			want:      true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := effectiveSubnetUnmanaged(build(tc.overrides), tc.subnet); got != tc.want {
				t.Errorf("effectiveSubnetUnmanaged(%q) = %v, want %v", tc.subnet, got, tc.want)
			}
		})
	}
}

func TestEffectiveVMNICs(t *testing.T) {
	baseNICs := []v1alpha1.VMNIC{
		{Name: testSubnetMgmt, Subnet: testVPCLab},
		{Name: testSubnetLAN, Subnet: testVPCLab},
	}
	overrideNICs := []v1alpha1.VMNIC{
		{Name: testSubnetMgmt, Subnet: testVPCLab},
		{Name: testSubnetLAN, Subnet: testVPCLab},
		{Name: "net", Subnet: "internet"},
	}
	vmSpec := &v1alpha1.BuildVM{Name: testVMBuilder, NICs: baseNICs}

	tests := []struct {
		name      string
		overrides *v1alpha1.BuildOverrides
		want      []v1alpha1.VMNIC
	}{
		{
			name:      "no overrides → base",
			overrides: nil,
			want:      baseNICs,
		},
		{
			name: "override matches VM → override",
			overrides: &v1alpha1.BuildOverrides{VMs: []v1alpha1.BuildVMOverride{
				{Name: testVMBuilder, NICs: overrideNICs},
			}},
			want: overrideNICs,
		},
		{
			name: "override for different VM → base",
			overrides: &v1alpha1.BuildOverrides{VMs: []v1alpha1.BuildVMOverride{
				{Name: "other-vm", NICs: overrideNICs},
			}},
			want: baseNICs,
		},
		{
			name: "override entry without nics → base",
			overrides: &v1alpha1.BuildOverrides{VMs: []v1alpha1.BuildVMOverride{
				{Name: testVMBuilder},
			}},
			want: baseNICs,
		},
		{
			name: "override with empty nics slice → base",
			overrides: &v1alpha1.BuildOverrides{VMs: []v1alpha1.BuildVMOverride{
				{Name: testVMBuilder, NICs: []v1alpha1.VMNIC{}},
			}},
			want: baseNICs,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			build := &v1alpha1.VirtualMachineBuild{
				Spec: v1alpha1.VirtualMachineBuildSpec{
					BuildOverrides: tc.overrides,
				},
			}
			got := effectiveVMNICs(build, vmSpec)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("effectiveVMNICs = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// TestEffectiveVMNICsIdentityInheritance covers the identity-field invariant:
// an override NIC sharing a name with a base NIC keeps the base NIC's mac,
// slot, and model, because guest state (e.g. Windows DHCP reservations keyed
// to the MAC) is baked during the build and clones boot with the base values.
func TestEffectiveVMNICsIdentityInheritance(t *testing.T) {
	tests := []struct {
		name     string
		base     []v1alpha1.VMNIC
		override []v1alpha1.VMNIC
		want     []v1alpha1.VMNIC
	}{
		{
			name: "conflicting mac/slot/model → base wins",
			base: []v1alpha1.VMNIC{
				{Name: testNIC2, Subnet: "dc", MAC: testMACAA, Slot: 2, Model: testModelE1000},
			},
			override: []v1alpha1.VMNIC{
				{Name: testNIC2, Subnet: "dc", MAC: testMACBB, Slot: 3, Model: busVirtio},
				{Name: testNIC1, Subnet: testDefaultName, MAC: "52:54:00:cc:cc:cc", Slot: 1, Model: testModelE1000},
			},
			want: []v1alpha1.VMNIC{
				{Name: testNIC2, Subnet: "dc", MAC: testMACAA, Slot: 2, Model: testModelE1000},
				{Name: testNIC1, Subnet: testDefaultName, MAC: "52:54:00:cc:cc:cc", Slot: 1, Model: testModelE1000},
			},
		},
		{
			name: "empty override fields inherit from base",
			base: []v1alpha1.VMNIC{
				{Name: testNIC2, Subnet: "dc", MAC: testMACAA, Slot: 2, Model: testModelE1000},
			},
			override: []v1alpha1.VMNIC{
				{Name: testNIC2, Subnet: "dc"},
			},
			want: []v1alpha1.VMNIC{
				{Name: testNIC2, Subnet: "dc", MAC: testMACAA, Slot: 2, Model: testModelE1000},
			},
		},
		{
			name: "empty base fields leave override values",
			base: []v1alpha1.VMNIC{
				{Name: testNIC2, Subnet: "dc"},
			},
			override: []v1alpha1.VMNIC{
				{Name: testNIC2, Subnet: "dc", MAC: testMACBB, Slot: 3, Model: busVirtio},
			},
			want: []v1alpha1.VMNIC{
				{Name: testNIC2, Subnet: "dc", MAC: testMACBB, Slot: 3, Model: busVirtio},
			},
		},
		{
			name: "override-only NIC untouched, subnet/ip stay overridable",
			base: []v1alpha1.VMNIC{
				{Name: testNIC2, Subnet: "dc", MAC: testMACAA, Slot: 2},
			},
			override: []v1alpha1.VMNIC{
				{Name: testNIC2, Subnet: testSubnetProvision, IP: "10.9.0.5", MAC: testMACBB, Slot: 2},
				{Name: testSubnetMgmt, Subnet: testSubnetProvision, MAC: "52:54:00:dd:dd:dd", Slot: 4},
			},
			want: []v1alpha1.VMNIC{
				{Name: testNIC2, Subnet: testSubnetProvision, IP: "10.9.0.5", MAC: testMACAA, Slot: 2},
				{Name: testSubnetMgmt, Subnet: testSubnetProvision, MAC: "52:54:00:dd:dd:dd", Slot: 4},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vmSpec := &v1alpha1.BuildVM{Name: testVMBuilder, NICs: tc.base}
			build := &v1alpha1.VirtualMachineBuild{
				Spec: v1alpha1.VirtualMachineBuildSpec{
					BuildOverrides: &v1alpha1.BuildOverrides{VMs: []v1alpha1.BuildVMOverride{
						{Name: testVMBuilder, NICs: tc.override},
					}},
				},
			}
			// Snapshot to prove inheriting identity fields never mutates the
			// authored override spec in place.
			origMAC := tc.override[0].MAC
			got := effectiveVMNICs(build, vmSpec)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("effectiveVMNICs = %#v, want %#v", got, tc.want)
			}
			if build.Spec.BuildOverrides.VMs[0].NICs[0].MAC != origMAC {
				t.Errorf("effectiveVMNICs mutated the override spec in place")
			}
		})
	}
}
