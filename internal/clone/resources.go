// SPDX-License-Identifier: GPL-3.0-only

package clone

import (
	"fmt"
	"math"
	"os"
	"strconv"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// AnnotationDeclaredCPU and AnnotationDeclaredMemory record a template VM's
	// declared (base spec) cpu and memory. The clone controller derives the
	// clone's pod requests from them instead of from the template's own
	// requests, which may already be scaled.
	AnnotationDeclaredCPU    = "ruddervirt.io/declared-cpu"
	AnnotationDeclaredMemory = "ruddervirt.io/declared-memory"

	// minCPURequestMilli is the smallest CPU request an overcommitted VM gets.
	minCPURequestMilli = 50
)

// vmPodSpecPath is the path to a VirtualMachine's VMI template spec.
var vmPodSpecPath = []string{"spec", "template", "spec"}

// vmPath returns vmPodSpecPath followed by fields, in a new slice.
func vmPath(fields ...string) []string {
	return append(append([]string{}, vmPodSpecPath...), fields...)
}

// Overcommit holds the ratios between a VM's declared resources and the pod
// requests the scheduler reserves for it. A ratio of 1 reserves the declared
// value (no overcommit). See docs/scaling.md.
type Overcommit struct {
	CPURatio    float64
	MemoryRatio float64
}

// VMScheduling is the operator-wide scheduling configuration applied to every
// VM the operator creates (build VMs and clone VMs).
type VMScheduling struct {
	Overcommit Overcommit
	// PriorityClassName is set on the VM pod template. Empty leaves it unset.
	PriorityClassName string
}

// LoadOvercommit reads <prefix>_CPU_OVERCOMMIT and <prefix>_MEMORY_OVERCOMMIT.
// A missing, invalid, or below-1 value becomes 1.
func LoadOvercommit(prefix string) Overcommit {
	return Overcommit{
		CPURatio:    envRatio(prefix + "_CPU_OVERCOMMIT"),
		MemoryRatio: envRatio(prefix + "_MEMORY_OVERCOMMIT"),
	}
}

func envRatio(name string) float64 {
	return normalizeRatio(parseRatio(os.Getenv(name)))
}

func parseRatio(v string) float64 {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 1
	}
	return f
}

func normalizeRatio(r float64) float64 {
	if math.IsNaN(r) || math.IsInf(r, 0) || r < 1 {
		return 1
	}
	return r
}

// ScaledCPURequest returns the pod CPU request for a VM that declares cpu.
// With ratio 1 the declared quantity is returned unchanged. Otherwise the
// request is cpu/ratio rounded up to a millicore, with a floor of 50m (or the
// declared value, if that is smaller).
func ScaledCPURequest(cpu resource.Quantity, ratio float64) resource.Quantity {
	ratio = normalizeRatio(ratio)
	if ratio == 1 {
		return cpu.DeepCopy()
	}
	declared := cpu.MilliValue()
	milli := int64(math.Ceil(float64(declared) / ratio))
	floor := min(int64(minCPURequestMilli), declared)
	milli = max(milli, floor)
	return *resource.NewMilliQuantity(milli, resource.DecimalSI)
}

// ScaledMemoryRequest returns the pod memory request for a VM that declares
// mem. With ratio 1 the declared quantity is returned unchanged. Otherwise the
// request is mem/ratio rounded up to a whole MiB.
func ScaledMemoryRequest(mem resource.Quantity, ratio float64) resource.Quantity {
	ratio = normalizeRatio(ratio)
	if ratio == 1 {
		return mem.DeepCopy()
	}
	const mi = 1 << 20
	mib := int64(math.Ceil(float64(mem.Value()) / ratio / mi))
	return *resource.NewQuantity(mib*mi, resource.BinarySI)
}

// SetResourceRequests sets the guest memory to the declared mem and the pod
// requests to the declared values scaled by oc. The guest's vCPU count
// (domain.cpu.cores) is left as it is.
func SetResourceRequests(vm *unstructured.Unstructured, cpu, mem resource.Quantity, oc Overcommit) error {
	cpuReq := ScaledCPURequest(cpu, oc.CPURatio)
	memReq := ScaledMemoryRequest(mem, oc.MemoryRatio)
	if err := unstructured.SetNestedField(vm.Object, mem.String(), vmPath("domain", "memory", "guest")...); err != nil {
		return fmt.Errorf("setting guest memory: %w", err)
	}
	if err := unstructured.SetNestedField(vm.Object, cpuReq.String(), vmPath("domain", "resources", "requests", "cpu")...); err != nil {
		return fmt.Errorf("setting cpu request: %w", err)
	}
	if err := unstructured.SetNestedField(vm.Object, memReq.String(), vmPath("domain", "resources", "requests", "memory")...); err != nil {
		return fmt.Errorf("setting memory request: %w", err)
	}
	return nil
}

// SetPriorityClassName sets the VM pod template's priorityClassName, or
// removes it when name is empty.
func SetPriorityClassName(vm *unstructured.Unstructured, name string) error {
	path := vmPath("priorityClassName")
	if name == "" {
		unstructured.RemoveNestedField(vm.Object, path...)
		return nil
	}
	return unstructured.SetNestedField(vm.Object, name, path...)
}

// DeclaredResources returns a template VM's declared cpu and memory. It reads
// the declared-resource annotations. A template converted before these
// annotations existed falls back to its pod requests, which were equal to the
// declared values before overcommit.
func DeclaredResources(vm *unstructured.Unstructured) (cpu, mem resource.Quantity, err error) {
	ann := vm.GetAnnotations()
	cpu, err = declaredQuantity(vm, ann[AnnotationDeclaredCPU], "cpu")
	if err != nil {
		return cpu, mem, err
	}
	mem, err = declaredQuantity(vm, ann[AnnotationDeclaredMemory], "memory")
	return cpu, mem, err
}

func declaredQuantity(vm *unstructured.Unstructured, annotation, resourceName string) (resource.Quantity, error) {
	v := annotation
	if v == "" {
		var found bool
		v, found, _ = unstructured.NestedString(vm.Object, vmPath("domain", "resources", "requests", resourceName)...)
		if !found || v == "" {
			return resource.Quantity{}, fmt.Errorf("template VM %s has no declared or requested %s", vm.GetName(), resourceName)
		}
	}
	q, err := resource.ParseQuantity(v)
	if err != nil {
		return resource.Quantity{}, fmt.Errorf("template VM %s: parsing %s %q: %w", vm.GetName(), resourceName, v, err)
	}
	return q, nil
}

// applyCloneScheduling sets a clone VM's pod requests from its template's
// declared resources scaled by sched, its priority class, and a preferred
// affinity that co-locates the clone's VMs on one node. The guest's vCPU
// count stays as the template has it.
func applyCloneScheduling(vm, templateVM *unstructured.Unstructured, cloneID string, sched VMScheduling) error {
	cpu, mem, err := DeclaredResources(templateVM)
	if err != nil {
		return err
	}
	if err := SetResourceRequests(vm, cpu, mem, sched.Overcommit); err != nil {
		return fmt.Errorf("setting resource requests: %w", err)
	}
	if err := SetPriorityClassName(vm, sched.PriorityClassName); err != nil {
		return fmt.Errorf("setting priority class: %w", err)
	}
	if err := unstructured.SetNestedField(vm.Object,
		PreferredPodAffinity(labelClone, cloneID), vmPath("affinity")...); err != nil {
		return fmt.Errorf("setting pod affinity: %w", err)
	}
	return nil
}
