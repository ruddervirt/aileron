// SPDX-License-Identifier: GPL-3.0-only

package build

import (
	"context"
	"strings"
	"testing"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	capNS      = "ruddervirt-system"
	rbdDriver  = "rook-ceph.rbd.csi.ceph.com"
	lhDriver   = "driver.longhorn.io"
	capBuildID = "bld"
)

func TestCaptureMethodFor(t *testing.T) {
	cases := map[string]captureMethod{
		"rook-ceph.rbd.csi.ceph.com":         captureFlatCopy,
		"openshift-storage.rbd.csi.ceph.com": captureFlatCopy,
		"rbd.csi.ceph.com.example":           captureKeepSource,
		"driver.longhorn.io":                 captureKeepSource,
		"local.csi.openebs.io":               captureKeepSource,
		"zfs.csi.openebs.io":                 captureKeepSource,
		"rancher.io/local-path":              captureKeepSource,
		"":                                   captureKeepSource,
	}
	for driver, want := range cases {
		if got := captureMethodFor(driver); got != want {
			t.Errorf("captureMethodFor(%q) = %v, want %v", driver, got, want)
		}
	}
}

func captureBuild() (*v1alpha1.VirtualMachineBuild, *v1alpha1.BuildVM) {
	b := &v1alpha1.VirtualMachineBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "build", Namespace: capNS},
		Spec: v1alpha1.VirtualMachineBuildSpec{VMs: []v1alpha1.BuildVM{{
			Name: testVMServer,
			Disks: []v1alpha1.BuildDisk{
				{Name: rootDiskName, Size: resource.MustParse("20Gi")},
				{Name: testDataDisk, Size: resource.MustParse("5Gi")},
			},
		}}},
		Status: v1alpha1.VirtualMachineBuildStatus{
			BuildID:        capBuildID,
			BuildNamespace: capNS,
			VMStatuses:     []v1alpha1.VMBuildStatus{{Name: testVMServer}},
		},
	}
	return b, &b.Spec.VMs[0]
}

// buildDisk returns a bound build-disk PVC, its PV and its (Succeeded) DV.
func buildDisk(name, driver, capacity string) []client.Object {
	sc := "standard"
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: capNS},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-" + name, StorageClassName: &sc},
		Status: corev1.PersistentVolumeClaimStatus{
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(capacity)},
		},
	}
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-" + name},
		Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			CSI: &corev1.CSIPersistentVolumeSource{Driver: driver, VolumeHandle: name},
		}},
	}
	return []client.Object{pvc, pv, dataVolume(name, map[string]any{fieldPVC: map[string]any{fieldName: "x"}}, PhaseSucceeded)}
}

func dataVolume(name string, source map[string]any, phase string) *unstructured.Unstructured {
	dv := &unstructured.Unstructured{Object: map[string]any{
		fieldSpec:   map[string]any{fieldSource: source},
		fieldStatus: map[string]any{fieldPhase: phase},
	}}
	dv.SetGroupVersionKind(dvGVK)
	dv.SetName(name)
	dv.SetNamespace(capNS)
	return dv
}

func captureClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(isoScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&batchv1.Job{}).Build()
}

func srcNames() (boot, data string) {
	return DiskDVName(capBuildID, "server", 0, "rootdisk"), DiskDVName(capBuildID, "server", 1, "data")
}

func outNames() (boot, data string) {
	return BuildNameForOutputDV(capBuildID, "server"), BuildNameForOutputDiskDV(capBuildID, "server", "data")
}

func getDV(t *testing.T, c client.Client, name string) (*unstructured.Unstructured, bool) {
	t.Helper()
	dv := &unstructured.Unstructured{}
	dv.SetGroupVersionKind(dvGVK)
	err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: capNS}, dv)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("getting DV %s: %v", name, err)
	}
	return dv, true
}

func setDVPhase(t *testing.T, c client.Client, name, phase string) {
	t.Helper()
	dv, ok := getDV(t, c, name)
	if !ok {
		t.Fatalf("DV %s not found", name)
	}
	_ = unstructured.SetNestedField(dv.Object, phase, "status", "phase")
	if err := c.Update(context.Background(), dv); err != nil {
		t.Fatalf("updating DV %s: %v", name, err)
	}
}

func setJobCondition(t *testing.T, c client.Client, name string, cond batchv1.JobConditionType) {
	t.Helper()
	job := &batchv1.Job{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: capNS}, job); err != nil {
		t.Fatalf("getting Job %s: %v", name, err)
	}
	job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: cond, Status: corev1.ConditionTrue, Message: "BackoffLimitExceeded"})
	if err := c.Status().Update(context.Background(), job); err != nil {
		t.Fatalf("updating Job %s status: %v", name, err)
	}
}

func TestDiskCapturer_KeepSource(t *testing.T) {
	srcBoot, srcData := srcNames()
	outBoot, outData := outNames()
	objs := append(buildDisk(srcBoot, lhDriver, "20Gi"), buildDisk(srcData, lhDriver, "5Gi")...)
	c := captureClient(t, objs...)
	b, vm := captureBuild()
	st := &b.Status.VMStatuses[0]

	phase, err := (&DiskCapturer{Client: c}).HandleVM(context.Background(), b, vm, st)
	if err != nil {
		t.Fatalf("HandleVM: %v", err)
	}
	if phase != v1alpha1.VMPhaseSucceeded {
		t.Fatalf("phase = %s, want Succeeded", phase)
	}
	if st.OutputDataVolume != capNS+"/"+srcBoot {
		t.Errorf("OutputDataVolume = %q, want the build disk %s", st.OutputDataVolume, srcBoot)
	}
	if len(st.OutputDataVolumes) != 1 || st.OutputDataVolumes[0].Name != testDataDisk || st.OutputDataVolumes[0].DataVolume != capNS+"/"+srcData {
		t.Errorf("OutputDataVolumes = %+v, want [data -> %s]", st.OutputDataVolumes, srcData)
	}
	for _, n := range []string{outBoot, outData} {
		if _, ok := getDV(t, c, n); ok {
			t.Errorf("keep-source must not create output DV %s", n)
		}
	}
}

func TestDiskCapturer_KeepSourceWaitsForBuildDisk(t *testing.T) {
	srcBoot, srcData := srcNames()
	objs := append(buildDisk(srcBoot, lhDriver, "20Gi"), buildDisk(srcData, lhDriver, "5Gi")...)
	c := captureClient(t, objs...)
	setDVPhase(t, c, srcData, "ImportInProgress")
	b, vm := captureBuild()
	st := &b.Status.VMStatuses[0]

	phase, err := (&DiskCapturer{Client: c}).HandleVM(context.Background(), b, vm, st)
	if err != nil {
		t.Fatalf("HandleVM: %v", err)
	}
	if phase != v1alpha1.VMPhaseDiskCaptured {
		t.Errorf("phase = %s, want DiskCaptured while a disk is not ready", phase)
	}
	// Outputs are recorded only when every disk is captured: capturingHandler
	// skips a VM whose OutputDataVolume is set.
	if st.OutputDataVolume != "" || st.OutputDataVolumes != nil {
		t.Errorf("outputs recorded early: %q %+v", st.OutputDataVolume, st.OutputDataVolumes)
	}
}

func TestDiskCapturer_KeepSourceToleratesGarbageCollectedDV(t *testing.T) {
	srcBoot, _ := srcNames()
	objs := buildDisk(srcBoot, lhDriver, "20Gi")[:2] // PVC and PV, no DV
	c := captureClient(t, objs...)
	b, vm := captureBuild()
	vm.Disks = vm.Disks[:1]
	st := &b.Status.VMStatuses[0]

	phase, err := (&DiskCapturer{Client: c}).HandleVM(context.Background(), b, vm, st)
	if err != nil || phase != v1alpha1.VMPhaseSucceeded {
		t.Fatalf("HandleVM = %s, %v; want Succeeded", phase, err)
	}
	if st.OutputDataVolume != capNS+"/"+srcBoot {
		t.Errorf("OutputDataVolume = %q", st.OutputDataVolume)
	}
}

func TestDiskCapturer_FlatCopy(t *testing.T) {
	srcBoot, _ := srcNames()
	outBoot, _ := outNames()
	c := captureClient(t, buildDisk(srcBoot, rbdDriver, "21Gi")...)
	b, vm := captureBuild()
	vm.Disks = vm.Disks[:1]
	st := &b.Status.VMStatuses[0]
	dc := &DiskCapturer{Client: c}
	ctx := context.Background()

	// 1. A blank output DV is created, sized from the actual capacity + headroom.
	phase, err := dc.HandleVM(ctx, b, vm, st)
	if err != nil || phase != v1alpha1.VMPhaseDiskCaptured {
		t.Fatalf("step 1: HandleVM = %s, %v", phase, err)
	}
	out, ok := getDV(t, c, outBoot)
	if !ok {
		t.Fatal("blank output DV not created")
	}
	if _, isBlank, _ := unstructured.NestedMap(out.Object, "spec", "source", "blank"); !isBlank {
		t.Errorf("output DV source = %v, want blank", out.Object[fieldSpec])
	}
	if size, _, _ := unstructured.NestedString(out.Object, "spec", "storage", "resources", "requests", "storage"); size != "24Gi" {
		t.Errorf("output DV size = %s, want 24Gi (21Gi capacity + 3Gi headroom)", size)
	}
	if sc, _, _ := unstructured.NestedString(out.Object, "spec", "storage", "storageClassName"); sc != "standard" {
		t.Errorf("output DV storage class = %q, want the build disk's class", sc)
	}
	if out.GetLabels()[LabelBuildID] != capBuildID {
		t.Errorf("output DV labels = %v, want build-id", out.GetLabels())
	}

	// 2. No Job until the blank DV is ready.
	jobName := diskCopyJobName(capBuildID, "server", "rootdisk")
	if _, err := dc.HandleVM(ctx, b, vm, st); err != nil {
		t.Fatalf("step 2: %v", err)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: jobName, Namespace: capNS}, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Fatalf("copy Job created before the blank DV succeeded (err=%v)", err)
	}

	// 3. Blank DV ready: the copy Job is created.
	setDVPhase(t, c, outBoot, PhaseSucceeded)
	phase, err = dc.HandleVM(ctx, b, vm, st)
	if err != nil || phase != v1alpha1.VMPhaseDiskCaptured {
		t.Fatalf("step 3: HandleVM = %s, %v", phase, err)
	}
	job := &batchv1.Job{}
	if err := c.Get(ctx, types.NamespacedName{Name: jobName, Namespace: capNS}, job); err != nil {
		t.Fatalf("copy Job not created: %v", err)
	}
	if job.Labels[LabelComponent] != LabelComponentDiskCopy || job.Labels[LabelBuildID] != capBuildID {
		t.Errorf("Job labels = %v", job.Labels)
	}
	pod := job.Spec.Template.Spec
	if !strings.Contains(pod.Containers[0].Command[2], "qemu-img convert -p -n --target-is-zero") {
		t.Errorf("Job command = %q", pod.Containers[0].Command)
	}
	claims := map[string]corev1.PersistentVolumeClaimVolumeSource{}
	for _, v := range pod.Volumes {
		claims[v.Name] = *v.PersistentVolumeClaim
	}
	if claims[volumeSrc].ClaimName != srcBoot || !claims[volumeSrc].ReadOnly {
		t.Errorf("src volume = %+v, want read-only %s", claims[volumeSrc], srcBoot)
	}
	if claims[volumeDst].ClaimName != outBoot || claims[volumeDst].ReadOnly {
		t.Errorf("dst volume = %+v, want writable %s", claims[volumeDst], outBoot)
	}
	if st.OutputDataVolume != "" {
		t.Errorf("output recorded before the copy finished: %q", st.OutputDataVolume)
	}

	// 4. Job complete: the "-out-" DV is the output.
	setJobCondition(t, c, jobName, batchv1.JobComplete)
	phase, err = dc.HandleVM(ctx, b, vm, st)
	if err != nil || phase != v1alpha1.VMPhaseSucceeded {
		t.Fatalf("step 4: HandleVM = %s, %v", phase, err)
	}
	if st.OutputDataVolume != capNS+"/"+outBoot {
		t.Errorf("OutputDataVolume = %q, want %s", st.OutputDataVolume, outBoot)
	}
}

func TestDiskCapturer_FlatCopyJobFailure(t *testing.T) {
	srcBoot, _ := srcNames()
	outBoot, _ := outNames()
	jobName := diskCopyJobName(capBuildID, "server", "rootdisk")
	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: jobName + "-abcde", Namespace: capNS, Labels: map[string]string{"job-name": jobName}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "copy",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 1, Message: "target image is 10 bytes, smaller than source image (20 bytes)\n",
			}},
		}}},
	}
	objs := append(buildDisk(srcBoot, rbdDriver, "20Gi"),
		dataVolume(outBoot, map[string]any{dvSourceBlank: map[string]any{}}, PhaseSucceeded), failedPod)
	c := captureClient(t, objs...)
	b, vm := captureBuild()
	vm.Disks = vm.Disks[:1]
	st := &b.Status.VMStatuses[0]
	dc := &DiskCapturer{Client: c}

	if _, err := dc.HandleVM(context.Background(), b, vm, st); err != nil {
		t.Fatalf("creating Job: %v", err)
	}
	setJobCondition(t, c, jobName, batchv1.JobFailed)
	phase, err := dc.HandleVM(context.Background(), b, vm, st)
	if phase != v1alpha1.VMPhaseFailed || err == nil {
		t.Fatalf("HandleVM = %s, %v; want Failed with an error", phase, err)
	}
	if !strings.Contains(err.Error(), "smaller than source image") {
		t.Errorf("error = %v, want the copy pod's message", err)
	}
}

// A build that was capturing when aileron was upgraded already has a
// PVC-clone "-out-" DV: it must finish that way, not switch methods.
func TestDiskCapturer_LegacyCloneOutputDV(t *testing.T) {
	srcBoot, _ := srcNames()
	outBoot, _ := outNames()
	legacy := dataVolume(outBoot, map[string]any{fieldPVC: map[string]any{fieldName: srcBoot, fieldNamespace: capNS}}, "CloneInProgress")
	c := captureClient(t, append(buildDisk(srcBoot, lhDriver, "20Gi"), legacy)...)
	b, vm := captureBuild()
	vm.Disks = vm.Disks[:1]
	st := &b.Status.VMStatuses[0]
	dc := &DiskCapturer{Client: c}

	phase, err := dc.HandleVM(context.Background(), b, vm, st)
	if err != nil || phase != v1alpha1.VMPhaseDiskCaptured {
		t.Fatalf("pending legacy DV: HandleVM = %s, %v", phase, err)
	}
	if st.OutputDataVolume != "" {
		t.Errorf("legacy DV still cloning, but output recorded: %q", st.OutputDataVolume)
	}

	setDVPhase(t, c, outBoot, PhaseSucceeded)
	phase, err = dc.HandleVM(context.Background(), b, vm, st)
	if err != nil || phase != v1alpha1.VMPhaseSucceeded {
		t.Fatalf("succeeded legacy DV: HandleVM = %s, %v", phase, err)
	}
	if st.OutputDataVolume != capNS+"/"+outBoot {
		t.Errorf("OutputDataVolume = %q, want the legacy %s", st.OutputDataVolume, outBoot)
	}
}

// Boot and secondary disks are captured independently: here the boot disk
// is kept (non-RBD) while the data disk is flat-copied (RBD).
func TestDiskCapturer_MixedDisks(t *testing.T) {
	srcBoot, srcData := srcNames()
	_, outData := outNames()
	objs := append(buildDisk(srcBoot, lhDriver, "20Gi"), buildDisk(srcData, rbdDriver, "5Gi")...)
	c := captureClient(t, objs...)
	b, vm := captureBuild()
	st := &b.Status.VMStatuses[0]
	dc := &DiskCapturer{Client: c}
	ctx := context.Background()

	if phase, err := dc.HandleVM(ctx, b, vm, st); err != nil || phase != v1alpha1.VMPhaseDiskCaptured {
		t.Fatalf("HandleVM = %s, %v", phase, err)
	}
	if st.OutputDataVolume != "" {
		t.Fatalf("boot output recorded while the data disk is still copying")
	}
	setDVPhase(t, c, outData, PhaseSucceeded)
	if _, err := dc.HandleVM(ctx, b, vm, st); err != nil {
		t.Fatal(err)
	}
	setJobCondition(t, c, diskCopyJobName(capBuildID, "server", "data"), batchv1.JobComplete)
	phase, err := dc.HandleVM(ctx, b, vm, st)
	if err != nil || phase != v1alpha1.VMPhaseSucceeded {
		t.Fatalf("HandleVM = %s, %v", phase, err)
	}
	if st.OutputDataVolume != capNS+"/"+srcBoot {
		t.Errorf("boot output = %q, want kept build disk", st.OutputDataVolume)
	}
	if len(st.OutputDataVolumes) != 1 || st.OutputDataVolumes[0].DataVolume != capNS+"/"+outData {
		t.Errorf("data output = %+v, want copied %s", st.OutputDataVolumes, outData)
	}
}

func TestDiskCapturer_MissingBuildDiskFails(t *testing.T) {
	c := captureClient(t)
	b, vm := captureBuild()
	vm.Disks = vm.Disks[:1]
	phase, err := (&DiskCapturer{Client: c}).HandleVM(context.Background(), b, vm, &b.Status.VMStatuses[0])
	if phase != v1alpha1.VMPhaseFailed || err == nil {
		t.Errorf("HandleVM = %s, %v; want Failed", phase, err)
	}
}

func TestDiskCopyJobName(t *testing.T) {
	if got := diskCopyJobName("vm-abc", "server", "rootdisk"); got != "vm-abc-copy-server-rootdisk" {
		t.Errorf("short name = %q", got)
	}
	long := diskCopyJobName("vm-smspfxs0xpy9ax3", "a-very-long-workstation-name", "supplemental-data-disk")
	if len(long) > 63 {
		t.Errorf("long name %q is %d chars, want <= 63", long, len(long))
	}
	if long == diskCopyJobName("vm-smspfxs0xpy9ax3", "a-very-long-workstation-name", "supplemental-data-disk2") {
		t.Error("truncated names must stay distinct")
	}
}

// TestCaptureThenTemplate_KeepSource runs capture and template provisioning
// back to back for a non-RBD build: the template VM must boot from the
// build disks, and those disks must survive the ephemeral cleanup.
func TestCaptureThenTemplate_KeepSource(t *testing.T) {
	srcBoot, srcData := srcNames()
	vmName := BuildNameForBuildVM(capBuildID, "server")
	vm := &unstructured.Unstructured{Object: map[string]any{
		fieldSpec: map[string]any{
			"runStrategy": "RerunOnFailure",
			fieldTemplate: map[string]any{fieldSpec: map[string]any{
				"domain": map[string]any{"devices": map[string]any{"disks": []any{
					map[string]any{fieldName: rootDiskName, fieldDisk: map[string]any{fieldBus: busVirtio}},
					map[string]any{fieldName: testDataDisk, fieldDisk: map[string]any{fieldBus: busVirtio}},
				}}},
				"volumes": []any{
					map[string]any{fieldName: rootDiskName, fieldDataVolume: map[string]any{fieldName: srcBoot}},
					map[string]any{fieldName: testDataDisk, fieldDataVolume: map[string]any{fieldName: srcData}},
				},
			}},
		},
	}}
	vm.SetGroupVersionKind(vmGVK)
	vm.SetName(vmName)
	vm.SetNamespace(capNS)

	s := isoScheme(t)
	s.AddKnownTypeWithName(vmGVK, &unstructured.Unstructured{})
	objs := append(buildDisk(srcBoot, lhDriver, "20Gi"), buildDisk(srcData, lhDriver, "5Gi")...)
	objs = append(objs, vm)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	b, vmSpec := captureBuild()
	ctx := context.Background()

	if phase, err := (&DiskCapturer{Client: c}).HandleVM(ctx, b, vmSpec, &b.Status.VMStatuses[0]); err != nil || phase != v1alpha1.VMPhaseSucceeded {
		t.Fatalf("capture: %s, %v", phase, err)
	}
	if phase, err := (&TemplateProvisioner{Client: c}).Handle(ctx, b); err != nil || phase != v1alpha1.BuildPhaseSucceeded {
		t.Fatalf("template: %s, %v", phase, err)
	}

	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(vmGVK)
	if err := c.Get(ctx, types.NamespacedName{Name: vmName, Namespace: capNS}, got); err != nil {
		t.Fatal(err)
	}
	if claim := claimName(t, volumeByName(t, got, "rootdisk")); claim != srcBoot {
		t.Errorf("template rootdisk claim = %q, want %s", claim, srcBoot)
	}
	if claim := claimName(t, volumeByName(t, got, "data")); claim != srcData {
		t.Errorf("template data claim = %q, want %s", claim, srcData)
	}
	for _, n := range []string{srcBoot, srcData} {
		if _, ok := getDV(t, c, n); !ok {
			t.Errorf("build disk DV %s was deleted but is the template's disk", n)
		}
	}
}
