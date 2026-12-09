// SPDX-License-Identifier: GPL-3.0-only

package clone

const (
	// Unstructured object field names.
	fieldClaimName             = "claimName"
	fieldKind                  = "kind"
	fieldName                  = "name"
	fieldPVC                   = "pvc"
	fieldPersistentVolumeClaim = "persistentVolumeClaim"

	// Kubernetes kinds.
	kindVirtualMachine = "VirtualMachine"

	// API groups.
	groupKubeVirt = "kubevirt.io"
	groupSnapshot = "snapshot.storage.k8s.io"

	// Label keys.
	labelBuild     = "ruddervirt.io/build"
	labelClone     = "ruddervirt.io/clone"
	labelComponent = "ruddervirt.io/component"
	labelSourceVM  = "ruddervirt.io/source-vm"

	// Shared string values.
	componentTemplate = "template"
	efiVarsSharedPath = "/var/run/efivars"
	efiVarsVolumePath = "/efivars"
)
