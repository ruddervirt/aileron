// SPDX-License-Identifier: GPL-3.0-only

package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// captureMethod is how DiskCapturer turns a finished build disk into the
// build's output disk.
type captureMethod int

const (
	// captureKeepSource records the build disk itself (the "-src-" DV) as the
	// output. No copy is made: the build VM is already halted and is converted
	// in place into the template, so nothing else uses the disk.
	captureKeepSource captureMethod = iota
	// captureFlatCopy copies the build disk into a new blank "-out-" DV with a
	// copy Job, so the output shares no blocks with (and has no parent chain
	// through) the build disk or its ancestors.
	captureFlatCopy
)

// LabelComponentDiskCopy is the component label value of flat-copy Jobs.
const LabelComponentDiskCopy = "disk-copy"

// captureMethodFor picks the capture method from the CSI driver of the build
// disk. This is the only place that knows about specific drivers.
//
// Copy-on-write drivers whose clones form parent chains with a depth limit
// get a flat copy, so every build output starts a fresh chain. Every other
// driver (longhorn, openebs, local-path, ...) either copies on clone already
// or has no chain limit, so keeping the build disk saves a full copy.
func captureMethodFor(csiDriver string) captureMethod {
	switch {
	case strings.HasSuffix(csiDriver, ".rbd.csi.ceph.com"):
		// Ceph RBD: each CDI csi-clone adds two levels to the image's parent
		// chain, and ceph-csi/krbd cap the chain depth.
		return captureFlatCopy
	default:
		return captureKeepSource
	}
}

// DiskCapturer handles the DiskCaptured phase for a single VM: turning every
// one of its build disks — boot and secondary alike — into an output disk.
// Capturing secondary disks (not just the boot disk) lets a buildRef child
// clone a parent's data disks the same way it clones the parent's boot disk
// (see resolveBuildRef in source.go).
type DiskCapturer struct {
	Client client.Client
}

func (d *DiskCapturer) HandleVM(ctx context.Context, build *v1alpha1.VirtualMachineBuild, vmSpec *v1alpha1.BuildVM, vmStatus *v1alpha1.VMBuildStatus) (v1alpha1.VMPhase, error) {
	// Output DVs are created in the build namespace (which becomes the template namespace).
	outputNS := BuildNS(build)
	srcNS := build.Status.BuildNamespace
	if srcNS == "" {
		srcNS = build.Namespace
	}

	allCaptured := true
	var bootOutput string
	var outputVolumes []v1alpha1.DiskOutputVolume

	for i, disk := range DefaultDisks(vmSpec) {
		srcName := DiskDVName(BuildID(build), vmSpec.Name, i, disk.Name)
		outputName := BuildNameForOutputDV(BuildID(build), vmSpec.Name)
		if i > 0 {
			outputName = BuildNameForOutputDiskDV(BuildID(build), vmSpec.Name, disk.Name)
		}
		output, err := d.captureDisk(ctx, build, vmSpec, disk, srcNS, srcName, outputNS, outputName)
		if err != nil {
			return v1alpha1.VMPhaseFailed, fmt.Errorf("capturing disk %s: %w", disk.Name, err)
		}
		if output == "" {
			allCaptured = false
			continue
		}
		if i == 0 {
			bootOutput = output
		} else {
			outputVolumes = append(outputVolumes, v1alpha1.DiskOutputVolume{Name: disk.Name, DataVolume: output})
		}
	}

	// Record outputs only once every disk is captured: capturingHandler
	// treats a non-empty OutputDataVolume as "this VM is done", so setting
	// it early would skip a still-running secondary disk.
	if !allCaptured {
		return v1alpha1.VMPhaseDiskCaptured, nil
	}
	vmStatus.OutputDataVolume = bootOutput
	if outputVolumes != nil {
		vmStatus.OutputDataVolumes = outputVolumes
	}
	return v1alpha1.VMPhaseSucceeded, nil
}

// captureDisk drives one disk's capture. It returns the output's
// "namespace/name" once captured, or "" while capture is still in progress.
func (d *DiskCapturer) captureDisk(ctx context.Context, build *v1alpha1.VirtualMachineBuild, vmSpec *v1alpha1.BuildVM, disk v1alpha1.BuildDisk, srcNS, srcName, outputNS, outputName string) (string, error) {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(dvGVK)
	err := d.Client.Get(ctx, types.NamespacedName{Name: outputName, Namespace: outputNS}, existing)
	if err != nil && !errors.IsNotFound(err) {
		return "", fmt.Errorf("checking output DataVolume %s: %w", outputName, err)
	}
	if err == nil {
		if _, isBlank, _ := unstructured.NestedMap(existing.Object, "spec", "source", "blank"); isBlank {
			// Flat copy already started.
			return d.continueFlatCopy(ctx, build, vmSpec, disk, existing, srcNS, srcName, outputNS, outputName)
		}
		// A PVC-clone output DV: created by an aileron version before the
		// capture method switch. Finish it the old way.
		return waitForOutputDV(existing, outputNS, outputName, vmSpec.Name)
	}

	srcPVC := &corev1.PersistentVolumeClaim{}
	if err := d.Client.Get(ctx, types.NamespacedName{Name: srcName, Namespace: srcNS}, srcPVC); err != nil {
		if errors.IsNotFound(err) {
			return "", fmt.Errorf("build disk PVC %s/%s not found", srcNS, srcName)
		}
		return "", fmt.Errorf("getting build disk PVC %s: %w", srcName, err)
	}
	if srcPVC.Spec.VolumeName == "" {
		return "", nil // not bound yet
	}
	driver, err := pvCSIDriver(ctx, d.Client, srcPVC.Spec.VolumeName)
	if err != nil {
		return "", err
	}

	switch captureMethodFor(driver) {
	case captureFlatCopy:
		size := flatCopySize(srcPVC, disk.Size)
		if err := d.createBlankOutputDV(ctx, build, vmSpec, outputNS, outputName, srcPVC, size); err != nil {
			return "", err
		}
		logf.FromContext(ctx).Info("Capturing disk by flat copy", "vm", vmSpec.Name, "disk", disk.Name,
			"csiDriver", driver, "output", outputName, "size", size.String())
		return "", nil
	default:
		return d.keepSource(ctx, srcNS, srcName)
	}
}

// keepSource records the build disk itself as the output once its DV has
// finished. A missing DV (e.g. garbage-collected by CDI after completion)
// is fine: the bound PVC holds the data.
func (d *DiskCapturer) keepSource(ctx context.Context, srcNS, srcName string) (string, error) {
	dv := &unstructured.Unstructured{}
	dv.SetGroupVersionKind(dvGVK)
	err := d.Client.Get(ctx, types.NamespacedName{Name: srcName, Namespace: srcNS}, dv)
	if err != nil && !errors.IsNotFound(err) {
		return "", fmt.Errorf("checking build disk DataVolume %s: %w", srcName, err)
	}
	if err == nil {
		if phase, _, _ := unstructured.NestedString(dv.Object, "status", "phase"); phase != PhaseSucceeded {
			return "", nil
		}
	}
	return srcNS + "/" + srcName, nil
}

// waitForOutputDV reports a pre-existing PVC-clone output DV's progress.
func waitForOutputDV(dv *unstructured.Unstructured, outputNS, outputName, vmName string) (string, error) {
	phase, _, _ := unstructured.NestedString(dv.Object, "status", "phase")
	switch phase {
	case PhaseSucceeded:
		return outputNS + "/" + outputName, nil
	case PhaseFailed:
		return "", fmt.Errorf("output DataVolume %s clone failed for VM %s", outputName, vmName)
	default:
		return "", nil
	}
}

// flatCopySize is the size of a flat-copy output: the build disk's actual
// capacity (which can exceed the spec size through CDI rounding or storage
// minimum allocations) plus pvcCloneHeadroom, so that the blank image CDI
// creates is never smaller than the build disk's image. The copy Job checks
// this again before writing.
func flatCopySize(srcPVC *corev1.PersistentVolumeClaim, requested resource.Quantity) resource.Quantity {
	size := requested.DeepCopy()
	if actual := srcPVC.Status.Capacity.Storage(); actual != nil && actual.Cmp(size) > 0 {
		size = actual.DeepCopy()
	}
	size.Add(resource.MustParse(pvcCloneHeadroom))
	return size
}

func (d *DiskCapturer) createBlankOutputDV(ctx context.Context, build *v1alpha1.VirtualMachineBuild, vmSpec *v1alpha1.BuildVM, outputNS, outputName string, srcPVC *corev1.PersistentVolumeClaim, size resource.Quantity) error {
	storage := map[string]any{
		fieldResources: map[string]any{
			fieldRequests: map[string]any{
				fieldStorage: size.String(),
			},
		},
		fieldVolumeMode: volumeModeFilesystem,
	}
	// Same storage class as the build disk, so the output stays on the
	// same driver (clones resolve their snapshot class from it).
	if srcPVC.Spec.StorageClassName != nil && *srcPVC.Spec.StorageClassName != "" {
		storage["storageClassName"] = *srcPVC.Spec.StorageClassName
	}

	dv := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "cdi.kubevirt.io/v1beta1",
			"kind":       kindDataVolume,
			fieldMetadata: map[string]any{
				fieldName:      outputName,
				fieldNamespace: outputNS,
				fieldLabels: map[string]any{
					LabelBuildID:        BuildID(build),
					LabelBuild:          build.Name,
					LabelBuildNamespace: build.Namespace,
					LabelVM:             vmSpec.Name,
				},
			},
			fieldSpec: map[string]any{
				fieldSource:  map[string]any{dvSourceBlank: map[string]any{}},
				fieldStorage: storage,
			},
		},
	}
	if err := d.Client.Create(ctx, dv); err != nil && !errors.IsAlreadyExists(err) {
		return fmt.Errorf("creating output DataVolume %s: %w", outputName, err)
	}
	return nil
}

// continueFlatCopy waits for the blank output DV, then runs the copy Job,
// and returns the output once the Job has succeeded.
func (d *DiskCapturer) continueFlatCopy(ctx context.Context, build *v1alpha1.VirtualMachineBuild, vmSpec *v1alpha1.BuildVM, disk v1alpha1.BuildDisk, outDV *unstructured.Unstructured, srcNS, srcName, outputNS, outputName string) (string, error) {
	phase, _, _ := unstructured.NestedString(outDV.Object, "status", "phase")
	switch phase {
	case PhaseSucceeded:
	case PhaseFailed:
		return "", fmt.Errorf("blank output DataVolume %s failed for VM %s", outputName, vmSpec.Name)
	default:
		return "", nil
	}

	jobName := diskCopyJobName(BuildID(build), vmSpec.Name, disk.Name)
	job := &batchv1.Job{}
	err := d.Client.Get(ctx, types.NamespacedName{Name: jobName, Namespace: outputNS}, job)
	if errors.IsNotFound(err) {
		// A pod can only mount PVCs from its own namespace.
		if srcNS != outputNS {
			return "", fmt.Errorf("build disk %s/%s and output %s/%s are in different namespaces", srcNS, srcName, outputNS, outputName)
		}
		job = diskCopyJob(build, vmSpec.Name, jobName, outputNS, srcName, outputName)
		if err := d.Client.Create(ctx, job); err != nil && !errors.IsAlreadyExists(err) {
			return "", fmt.Errorf("creating disk copy Job %s: %w", jobName, err)
		}
		logf.FromContext(ctx).Info("Created disk copy Job", "job", jobName, "src", srcName, "output", outputName)
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("checking disk copy Job %s: %w", jobName, err)
	}

	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return outputNS + "/" + outputName, nil
		case batchv1.JobFailed:
			msg := c.Message
			if detail := d.copyPodFailure(ctx, outputNS, jobName); detail != "" {
				msg = detail
			}
			return "", fmt.Errorf("disk copy Job %s failed: %s", jobName, msg)
		}
	}
	return "", nil
}

// copyPodFailure returns the termination message (the log tail, through
// FallbackToLogsOnError) of a failed copy pod, or "".
func (d *DiskCapturer) copyPodFailure(ctx context.Context, ns, jobName string) string {
	pods := &corev1.PodList{}
	if err := d.Client.List(ctx, pods, client.InNamespace(ns), client.MatchingLabels{"job-name": jobName}); err != nil {
		return ""
	}
	for _, p := range pods.Items {
		for _, cs := range p.Status.ContainerStatuses {
			if t := cs.State.Terminated; t != nil && t.ExitCode != 0 && t.Message != "" {
				return strings.TrimSpace(t.Message)
			}
		}
	}
	return ""
}

// diskCopyJobName returns a Job name for a disk copy that fits the 63
// character label-value limit (the Job controller labels its pods with it).
func diskCopyJobName(buildID, vmName, diskName string) string {
	name := fmt.Sprintf("%s-copy-%s-%s", buildID, vmName, diskName)
	if len(name) <= 63 {
		return name
	}
	h := sha256.Sum256([]byte(name))
	return strings.TrimRight(name[:54], "-.") + "-" + hex.EncodeToString(h[:4])
}

// diskCopyScript copies the build disk image into the output's blank image.
// -n writes into the file CDI created (keeping its size and ownership), and
// --target-is-zero skips zero blocks so the copy stays thin. A retry after a
// partial copy is safe: every region is either rewritten with source data or
// skipped because it is zero in the source too.
const diskCopyScript = `set -eu
src=/src/disk.img
dst=/dst/disk.img
[ -f "$src" ] || { echo "source image $src not found" >&2; exit 1; }
[ -f "$dst" ] || { echo "target image $dst not found" >&2; exit 1; }
ss=$(stat -c %s "$src")
ds=$(stat -c %s "$dst")
if [ "$ds" -lt "$ss" ]; then
  echo "target image is $ds bytes, smaller than source image ($ss bytes)" >&2
  exit 1
fi
qemu-img convert -p -n --target-is-zero -f raw -O raw "$src" "$dst"
sync
echo "copied $ss-byte image into $ds-byte image"
`

func diskCopyJob(build *v1alpha1.VirtualMachineBuild, vmName, jobName, ns, srcPVC, dstPVC string) *batchv1.Job {
	backoffLimit := int32(2)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: ns,
			Labels: map[string]string{
				LabelBuildID:        BuildID(build),
				LabelBuild:          build.Name,
				LabelBuildNamespace: build.Namespace,
				LabelComponent:      LabelComponentDiskCopy,
				LabelVM:             vmName,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoffLimit,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						LabelBuildID:   BuildID(build),
						LabelComponent: LabelComponentDiskCopy,
					},
				},
				Spec: corev1.PodSpec{
					RestartPolicy:    corev1.RestartPolicyNever,
					ImagePullSecrets: imagePullSecrets(),
					Containers: []corev1.Container{{
						Name:                     "copy",
						Image:                    helperImage(),
						Command:                  []string{"/bin/sh", "-c", diskCopyScript},
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
						VolumeMounts: []corev1.VolumeMount{
							{Name: volumeSrc, MountPath: "/src", ReadOnly: true},
							{Name: volumeDst, MountPath: "/dst"},
						},
					}},
					Volumes: []corev1.Volume{
						{
							Name: volumeSrc,
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: srcPVC, ReadOnly: true},
							},
						},
						{
							Name: volumeDst,
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: dstPVC},
							},
						},
					},
				},
			},
		},
	}
	return job
}

// pvCSIDriver returns the CSI driver of a PersistentVolume, or "" for a
// non-CSI volume.
func pvCSIDriver(ctx context.Context, c client.Client, pvName string) (string, error) {
	pv := &corev1.PersistentVolume{}
	if err := c.Get(ctx, types.NamespacedName{Name: pvName}, pv); err != nil {
		return "", fmt.Errorf("getting PV %s: %w", pvName, err)
	}
	if pv.Spec.CSI == nil {
		return "", nil
	}
	return pv.Spec.CSI.Driver, nil
}
