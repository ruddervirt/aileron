// SPDX-License-Identifier: GPL-3.0-only

package controller

const (
	// Unstructured object field names.
	fieldMetadata   = "metadata"
	fieldName       = "name"
	fieldPhase      = "phase"
	fieldProperties = "properties"
	fieldSpec       = "spec"

	// Test fixtures.
	testBuildName       = "bld"
	testCloneA          = "clone-a"
	testCloneNS         = "ns-abc"
	testCommand         = "echo hi"
	testDefaultName     = "default"
	testGradeA          = "grade-a"
	testGradeB          = "grade-b"
	testGradeC          = "grade-c"
	testImage           = "quay.io/containerdisks/ubuntu:22.04"
	testNS1             = "ns1"
	testNSDone          = "ns-done"
	testNSPrev          = "ns-prev"
	testOne             = "one"
	testPhaseScheduling = "Scheduling"
	testRootDisk        = "rootdisk"
	testServer          = "server"
	testSubnetCIDR      = "10.0.1.0/24"
	testSubnetCIDR99    = "10.0.99.0/24"
	testSubnetLAN       = "lan"
	testSubnetMgmt      = "mgmt"
	testTemplateName    = "ubuntu-base"
	testTenantNS        = "tenant"
	testVMOther         = "vm-other"
)
