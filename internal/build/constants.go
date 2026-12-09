// SPDX-License-Identifier: GPL-3.0-only

package build

const (
	// Unstructured object field names.
	fieldBus        = "bus"
	fieldClaimName  = "claimName"
	fieldDataVolume = "dataVolume"
	fieldDisk       = "disk"
	fieldLabels     = "labels"
	fieldMetadata   = "metadata"
	fieldName       = "name"
	fieldNamespace  = "namespace"
	fieldPVC        = "pvc"
	fieldReason     = "reason"
	fieldRequests   = "requests"
	fieldResources  = "resources"
	fieldSource     = "source"
	fieldSpec       = "spec"
	fieldStatus     = "status"
	fieldStorage    = "storage"
	fieldType       = "type"
	fieldURL        = "url"
	fieldVolumeMode = "volumeMode"

	// Kubernetes kinds.
	kindDataVolume             = "DataVolume"
	kindDataVolumeList         = "DataVolumeList"
	kindVirtualMachine         = "VirtualMachine"
	kindVirtualMachineInstance = "VirtualMachineInstance"

	// API groups.
	groupCDI      = "cdi.kubevirt.io"
	groupKubeVirt = "kubevirt.io"

	// Shared string values.
	busVirtio               = "virtio"
	cloudInitVolumeName     = "cloudinit"
	componentCoordinator    = "coordinator"
	componentRelay          = "relay"
	componentTemplate       = "template"
	defaultNICName          = "default"
	defaultOperatorNS       = "ruddervirt-system"
	defaultVPCName          = "vpc"
	dvReasonError           = "Error"
	dvSourceBlank           = "blank"
	efiMountPath            = "/efi"
	httpDirMountPath        = "/http"
	rootDiskName            = "rootdisk"
	schemeHTTP              = "http"
	versionCDI              = "v1beta1"
	vmConditionSynchronized = "Synchronized"
	volumeDst               = "dst"
	volumeEFI               = "efi"
	volumeHTTPDir           = "httpdir"
	volumeModeFilesystem    = "Filesystem"
	volumeSrc               = "src"
)
