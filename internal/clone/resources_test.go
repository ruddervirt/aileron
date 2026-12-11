// SPDX-License-Identifier: GPL-3.0-only

package clone

import (
	"context"
	"math"
	"testing"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testMem4Gi        = "4Gi"
	testCPU100m       = "100m"
	testPriorityClass = "aileron-vm"
)

func TestScaledCPURequest(t *testing.T) {
	cases := []struct {
		cpu   string
		ratio float64
		want  string
	}{
		{"2", 1, "2"},                 // ratio 1 keeps the declared quantity as written
		{testCPU100m, 1, testCPU100m}, // fractional declared value, ratio 1
		{"2", 4, "500m"},
		{"2", 8, "250m"},
		{"1", 3, "334m"},        // rounds up to a millicore
		{"2", 100, "50m"},       // floor
		{testCPU100m, 4, "50m"}, // floor applies to fractional values too
		{"30m", 4, "30m"},       // floor never exceeds the declared value
		{"2", 0.5, "2"},         // below 1 becomes 1
		{"2", math.NaN(), "2"},
	}
	for _, c := range cases {
		got := ScaledCPURequest(resource.MustParse(c.cpu), c.ratio)
		if got.String() != c.want {
			t.Errorf("ScaledCPURequest(%s, %v) = %s, want %s", c.cpu, c.ratio, got.String(), c.want)
		}
	}
}

func TestScaledMemoryRequest(t *testing.T) {
	cases := []struct {
		mem   string
		ratio float64
		want  string
	}{
		{testMem4Gi, 1, testMem4Gi},
		{testMem4Gi, 2, "2Gi"},
		{testMem4Gi, 1.25, "3277Mi"}, // 3276.8Mi rounds up to a whole MiB
		{"256Mi", 1.5, "171Mi"},
		{testMem4Gi, 0, testMem4Gi}, // below 1 becomes 1
	}
	for _, c := range cases {
		got := ScaledMemoryRequest(resource.MustParse(c.mem), c.ratio)
		if got.String() != c.want {
			t.Errorf("ScaledMemoryRequest(%s, %v) = %s, want %s", c.mem, c.ratio, got.String(), c.want)
		}
	}
}

func TestLoadOvercommit(t *testing.T) {
	t.Setenv("TEST_CPU_OVERCOMMIT", "4")
	t.Setenv("TEST_MEMORY_OVERCOMMIT", "not-a-number")
	oc := LoadOvercommit("TEST")
	if oc.CPURatio != 4 || oc.MemoryRatio != 1 {
		t.Errorf("LoadOvercommit = %+v, want CPU 4, memory 1", oc)
	}

	t.Setenv("TEST_CPU_OVERCOMMIT", "0.5")
	t.Setenv("TEST_MEMORY_OVERCOMMIT", "")
	oc = LoadOvercommit("TEST")
	if oc.CPURatio != 1 || oc.MemoryRatio != 1 {
		t.Errorf("LoadOvercommit = %+v, want 1 and 1", oc)
	}
}

func TestSetResourceRequests(t *testing.T) {
	vm := makeTemplateVM("vm-b1", "web", false)
	if err := SetResourceRequests(vm, resource.MustParse("2"), resource.MustParse(testMem4Gi),
		Overcommit{CPURatio: 4, MemoryRatio: 2}); err != nil {
		t.Fatal(err)
	}
	assertDomain(t, vm, 2, testMem4Gi, "500m", "2Gi")
}

func TestDeclaredResources(t *testing.T) {
	// Legacy template: falls back to the pod requests.
	legacy := makeTemplateVM("vm-b1", "web", false)
	cpu, mem, err := DeclaredResources(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if cpu.String() != "2" || mem.String() != testMem4Gi {
		t.Errorf("legacy declared = %s/%s, want 2/4Gi", cpu.String(), mem.String())
	}

	// Annotated template: annotations win over already-scaled requests.
	annotated := makeTemplateVM("vm-b2", "web", false)
	annotated.SetAnnotations(map[string]string{AnnotationDeclaredCPU: "1.5", AnnotationDeclaredMemory: "3Gi"})
	cpu, mem, err = DeclaredResources(annotated)
	if err != nil {
		t.Fatal(err)
	}
	if cpu.String() != "1500m" || mem.String() != "3Gi" {
		t.Errorf("annotated declared = %s/%s, want 1500m/3Gi", cpu.String(), mem.String())
	}

	// No annotation and no request: error instead of a zero request.
	empty := makeTemplateVM("vm-b3", "web", false)
	unstructured.RemoveNestedField(empty.Object, vmPath("domain", "resources")...)
	if _, _, err := DeclaredResources(empty); err == nil {
		t.Error("expected an error for a template with no declared or requested resources")
	}
}

func TestSetPriorityClassName(t *testing.T) {
	vm := makeTemplateVM("vm-b1", "web", false)
	if err := SetPriorityClassName(vm, testPriorityClass); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := unstructured.NestedString(vm.Object, vmPath("priorityClassName")...); got != testPriorityClass {
		t.Errorf("priorityClassName = %q, want aileron-vm", got)
	}
	if err := SetPriorityClassName(vm, ""); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := unstructured.NestedString(vm.Object, vmPath("priorityClassName")...); found {
		t.Error("priorityClassName should be removed when the name is empty")
	}
}

// ensureCloneVM runs ensureVirtualMachine for a single non-EFI template and
// returns the created clone VM.
func ensureCloneVM(t *testing.T, templateVM *unstructured.Unstructured, cloneID string, sched VMScheduling) *unstructured.Unstructured {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()

	shortName := templateVMShortName(templateVM)
	volumeStates := []v1alpha1.CloneVolumeStatus{{
		VolumeName:                testRootDisk,
		SourceVMName:              templateVM.GetName(),
		PersistentVolumeClaimName: cloneID + "-out-" + shortName,
	}}
	if err := ensureVirtualMachine(context.Background(), c, templateVM, cloneID, cloneTestNS, "", volumeStates, nil, nil, nil, sched); err != nil {
		t.Fatal(err)
	}
	created := &unstructured.Unstructured{}
	created.SetGroupVersionKind(vmGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: CloneVMName(cloneID, shortName), Namespace: cloneTestNS}, created); err != nil {
		t.Fatal(err)
	}
	return created
}

func TestEnsureVirtualMachine_ScalesLegacyTemplateRequests(t *testing.T) {
	templateVM := makeTemplateVM("vm-build1", "web", false)
	created := ensureCloneVM(t, templateVM, "ns-clone1",
		VMScheduling{Overcommit: Overcommit{CPURatio: 4, MemoryRatio: 1}, PriorityClassName: testPriorityClass})

	assertDomain(t, created, 2, testMem4Gi, "500m", testMem4Gi)
	if got, _, _ := unstructured.NestedString(created.Object, vmPath("priorityClassName")...); got != testPriorityClass {
		t.Errorf("priorityClassName = %q, want aileron-vm", got)
	}
}

func TestEnsureVirtualMachine_UsesDeclaredAnnotations(t *testing.T) {
	// The template's requests are scaled already; the annotations hold the
	// declared values, and the clone ratio applies to those.
	templateVM := makeTemplateVM("vm-build2", "web", false)
	templateVM.SetAnnotations(map[string]string{AnnotationDeclaredCPU: "4", AnnotationDeclaredMemory: "8Gi"})
	_ = unstructured.SetNestedField(templateVM.Object, int64(4), vmPath("domain", "cpu", "cores")...)
	_ = unstructured.SetNestedField(templateVM.Object, "priority-from-build", vmPath("priorityClassName")...)

	created := ensureCloneVM(t, templateVM, "ns-clone2",
		VMScheduling{Overcommit: Overcommit{CPURatio: 8, MemoryRatio: 2}})

	assertDomain(t, created, 4, "8Gi", "500m", testMem4Gi)
	if _, found, _ := unstructured.NestedString(created.Object, vmPath("priorityClassName")...); found {
		t.Error("an empty clone priority class should remove the template's priorityClassName")
	}
}

func TestEnsureVirtualMachine_RatioOneKeepsDeclaredRequests(t *testing.T) {
	templateVM := makeTemplateVM("vm-build3", "web", false)
	created := ensureCloneVM(t, templateVM, "ns-clone3", VMScheduling{})
	assertDomain(t, created, 2, testMem4Gi, "2", testMem4Gi)
}

// assertDomain checks a VM's guest vCPU count, guest memory, and pod requests.
func assertDomain(t *testing.T, vm *unstructured.Unstructured, cores int64, guestMem, cpuReq, memReq string) {
	t.Helper()
	gotCores, _, _ := unstructured.NestedInt64(vm.Object, vmPath("domain", "cpu", "cores")...)
	if gotCores != cores {
		t.Errorf("cores = %d, want %d", gotCores, cores)
	}
	checks := []struct {
		path []string
		want string
	}{
		{vmPath("domain", "memory", "guest"), guestMem},
		{vmPath("domain", "resources", "requests", "cpu"), cpuReq},
		{vmPath("domain", "resources", "requests", "memory"), memReq},
	}
	for _, c := range checks {
		got, _, _ := unstructured.NestedString(vm.Object, c.path...)
		if got != c.want {
			t.Errorf("%v = %q, want %q", c.path, got, c.want)
		}
	}
}
