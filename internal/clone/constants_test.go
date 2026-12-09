// SPDX-License-Identifier: GPL-3.0-only

package clone

const (
	// Unstructured object field names.
	fieldAPIVersion = "apiVersion"
	fieldLabels     = "labels"
	fieldMetadata   = "metadata"
	fieldNamespace  = "namespace"
	fieldSpec       = "spec"
	fieldTemplate   = "template"
	fieldVolumes    = "volumes"

	// Test fixtures.
	testAlpha              = "alpha"
	testCloneID            = "ns-abc123"
	testDef                = "def"
	testEFIVarsPVC         = "ns-abc123-module-efivars"
	testKubeVirtAPIVersion = "kubevirt.io/v1"
	testModule             = "module"
	testNIC1               = "nic1"
	testNIC2               = "nic2"
	testOutModule          = "out-module"
	testRootDisk           = "rootdisk"
	testRootDiskPVC        = "ns-abc123-module-rootdisk"
	testSidecarImage       = "ghcr.io/ruddervirt/aileron/sidecar:latest"
	testSize256Mi          = "256Mi"
	testSize37Gi           = "37Gi"
	testSnapRootDisk       = "snap-rootdisk"
	testStorageClass       = "rook-ceph-block"
	testTemplateVM         = "tpl-vm"
)
