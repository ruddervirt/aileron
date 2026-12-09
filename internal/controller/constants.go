// SPDX-License-Identifier: GPL-3.0-only

package controller

const (
	// Kubernetes kinds.
	kindPersistentVolumeClaim  = "PersistentVolumeClaim"
	kindVirtualMachine         = "VirtualMachine"
	kindVirtualMachineBuild    = "VirtualMachineBuild"
	kindVirtualMachineInstance = "VirtualMachineInstance"
	kindVirtualMachineList     = "VirtualMachineList"
	kindVolumeSnapshot         = "VolumeSnapshot"

	// API groups.
	groupKubeVirt = "kubevirt.io"
	groupSnapshot = "snapshot.storage.k8s.io"

	// Shared string values.
	defaultInterfaceName = "eth0"
	defaultSubnetName    = "default"
	metricLabelPhase     = "phase"
	reasonReady          = "Ready"
	statusFailed         = "Failed"
)
