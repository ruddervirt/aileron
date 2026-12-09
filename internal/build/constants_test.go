// SPDX-License-Identifier: GPL-3.0-only

package build

const (
	// Unstructured object field names.
	fieldConditions = "conditions"
	fieldMessage    = "message"
	fieldPhase      = "phase"
	fieldTemplate   = "template"

	// Test fixtures.
	testAutounattendFile = "Autounattend.xml"
	testBaseBuild        = "base"
	testBuildA           = "bld-a"
	testBuildID1         = "vm-test1"
	testChildBuild       = "child"
	testDVServer         = "bld-server"
	testDVServerData     = "bld-server-data"
	testDVSrcServer      = "bld-src-server"
	testDataDisk         = "data"
	testDefaultName      = "default"
	testFileContent      = "content"
	testLANCIDR          = "192.168.1.0/24"
	testLinkLocalIPv6    = "fe80::1"
	testMAC01            = "52:54:00:00:00:01"
	testMACAA            = "52:54:00:aa:aa:aa"
	testMACBB            = "52:54:00:bb:bb:bb"
	testModelE1000       = "e1000"
	testNIC0             = "nic0"
	testNIC1             = "nic1"
	testNIC2             = "nic2"
	testOperatorNS       = "op-ns"
	testParentBuild      = "parent"
	testPodRunningMsg    = "Pod is running"
	testReasonPending    = "Pending"
	testRoutableIPv6     = "2001:db8::1"
	testSubnetCIDR       = "10.0.1.0/24"
	testSubnetLAN        = "lan"
	testSubnetMgmt       = "mgmt"
	testSubnetProvision  = "provision"
	testVMBuilder        = "builder"
	testVMIPv4           = "10.0.1.4"
	testVMInstaller      = "installer"
	testVMNamespace      = "vm-bld"
	testVMOne            = "one"
	testVMServer         = "server"
	testVPCLab           = "lab"
	testVPCPrivate       = "private"
	testVPCUplink        = "uplink"
	testWebserver        = "webserver"
	testWebserverEFIVars = "bld-webserver-efivars"
	testWebserverVMName  = "bld-webserver"

	// Shared string values.
	conditionStatusTrue = "True"
	dvConditionRunning  = "Running"
)
