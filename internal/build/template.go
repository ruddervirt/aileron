// SPDX-License-Identifier: GPL-3.0-only

package build

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
	"github.com/ruddervirt/aileron/internal/clone"
	"github.com/ruddervirt/aileron/internal/kubevirt"
	"github.com/ruddervirt/aileron/internal/network"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// TemplateProvisioner handles the TemplateProvisioning phase:
// cleaning up ephemeral build resources and converting the halted build VMs
// into template VMs by patching them in-place. This preserves all domain-level
// settings (firmware, features, CPU, memory, devices) automatically — only
// instance-specific fields (volumes, networks, annotations) are stripped.
type TemplateProvisioner struct {
	Client client.Client
}

func (t *TemplateProvisioner) Handle(ctx context.Context, build *v1alpha1.VirtualMachineBuild) (v1alpha1.BuildPhase, error) {
	logger := log.FromContext(ctx)
	buildNS := BuildNS(build)

	// Step 1: Delete non-VM ephemeral resources (source DVs, ISOs, relay pod, etc.).
	// A failure here (e.g. a transient API error or a CDI finalizer race) must keep
	// the build in this same phase so the next reconcile retries the sweep — this
	// phase never runs again once it advances to BuildPhaseSucceeded, so a
	// fire-and-forget delete here would otherwise orphan the resource permanently.
	if err := t.cleanupEphemeralResources(ctx, build, buildNS); err != nil {
		return v1alpha1.BuildPhaseTemplateProvisioning, fmt.Errorf("cleaning up ephemeral build resources: %w", err)
	}

	// Build the network topology annotation (shared across all template VMs).
	topoAnnotation := t.buildNetworkTopology(build)

	// Step 2: Convert each build VM into a template VM in-place.
	for i := range build.Spec.VMs {
		vmSpec := &build.Spec.VMs[i]
		vmName := BuildNameForBuildVM(BuildID(build), vmSpec.Name)
		pvcName, diskClaims := outputClaims(build, vmSpec)

		converted, err := t.convertToTemplate(ctx, build, buildNS, vmName, pvcName, diskClaims, vmSpec, topoAnnotation)
		if err != nil {
			return v1alpha1.BuildPhaseFailed, fmt.Errorf("converting build VM %s to template: %w", vmName, err)
		}
		if converted {
			logger.Info("Converted build VM to template", "vm", vmName, "namespace", buildNS)
		}
	}

	// Step 3: Set templateNamespace.
	build.Status.TemplateNamespace = buildNS

	return v1alpha1.BuildPhaseSucceeded, nil
}

// cleanupEphemeralResources deletes source DVs, ISOs, relay pod, SSH secret,
// and egress gateways from the build namespace. Build VMs are NOT deleted —
// they are converted to templates in-place by convertToTemplate.
//
// Every delete failure is collected and returned (joined) rather than only logged:
// Handle keeps the build in TemplateProvisioning when this returns an error, so the
// next reconcile retries the sweep. Handle only advances past this phase once cleanup
// has actually succeeded (or the resource is already gone, per errors.IsNotFound) —
// this phase never runs again afterward, so a swallowed failure here previously
// orphaned the resource (most notably the per-VM "-src-" DataVolume) permanently.
func (t *TemplateProvisioner) cleanupEphemeralResources(ctx context.Context, build *v1alpha1.VirtualMachineBuild, buildNS string) error {
	var errs []error

	// Delete source DVs (the import DVs, not the output DVs) — boot disk and
	// every secondary disk, now that DiskCapturer has copied each into its
	// own output DV. A source DV that DiskCapturer kept as the output
	// itself (captureKeepSource) is the template's disk and is kept.
	for _, vmSpec := range build.Spec.VMs {
		recorded := recordedOutputs(build, vmSpec.Name)
		dvName := BuildNameForBuildVMDataVolume(BuildID(build), vmSpec.Name)
		dv := &unstructured.Unstructured{}
		dv.SetGroupVersionKind(schema.GroupVersionKind{
			Group: groupCDI, Version: versionCDI, Kind: kindDataVolume,
		})
		dv.SetName(dvName)
		dv.SetNamespace(buildNS)
		if !recorded[buildNS+"/"+dvName] {
			if err := t.deleteAndCollect(ctx, dv, "source DV "+dvName); err != nil {
				errs = append(errs, err)
			}
		}

		for i, disk := range DefaultDisks(&vmSpec) {
			if i == 0 {
				continue
			}
			extraDVName := DiskDVName(BuildID(build), vmSpec.Name, i, disk.Name)
			extraDV := &unstructured.Unstructured{}
			extraDV.SetGroupVersionKind(schema.GroupVersionKind{
				Group: groupCDI, Version: versionCDI, Kind: kindDataVolume,
			})
			extraDV.SetName(extraDVName)
			extraDV.SetNamespace(buildNS)
			if recorded[buildNS+"/"+extraDVName] {
				continue
			}
			if err := t.deleteAndCollect(ctx, extraDV, "source DV "+extraDVName); err != nil {
				errs = append(errs, err)
			}
		}
	}

	// Delete ISO clone DVs in the build namespace.
	isoCloneList := &unstructured.UnstructuredList{}
	isoCloneList.SetGroupVersionKind(schema.GroupVersionKind{
		Group: groupCDI, Version: versionCDI, Kind: kindDataVolumeList,
	})
	if err := t.Client.List(ctx, isoCloneList,
		client.InNamespace(buildNS),
		client.MatchingLabels{
			"ruddervirt.io/iso-clone": valueTrue,
			LabelBuildID:              BuildID(build),
		},
	); err != nil {
		log.FromContext(ctx).Error(err, "Failed to list ISO clone DVs")
		errs = append(errs, fmt.Errorf("listing ISO clone DVs: %w", err))
	} else {
		for i := range isoCloneList.Items {
			dv := &isoCloneList.Items[i]
			if err := t.deleteAndCollect(ctx, dv, "ISO clone DV "+dv.GetName()); err != nil {
				errs = append(errs, err)
			}
		}
	}

	// Delete finished disk copy Jobs (captureFlatCopy) with their pods.
	copyJobs := &batchv1.JobList{}
	if err := t.Client.List(ctx, copyJobs,
		client.InNamespace(buildNS),
		client.MatchingLabels{LabelBuildID: BuildID(build), LabelComponent: LabelComponentDiskCopy},
	); err != nil {
		errs = append(errs, fmt.Errorf("listing disk copy Jobs: %w", err))
	} else {
		for i := range copyJobs.Items {
			job := &copyJobs.Items[i]
			if err := t.Client.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !errors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("deleting disk copy Job %s: %w", job.Name, err))
			}
		}
	}

	// Delete relay pod.
	relayPodName := RelayPodName(BuildID(build))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: relayPodName, Namespace: buildNS}}
	if err := t.deleteAndCollect(ctx, pod, "relay pod "+relayPodName); err != nil {
		errs = append(errs, err)
	}

	// Delete SSH key secret.
	secretName := SSHKeySecretName(BuildID(build))
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: buildNS}}
	if err := t.deleteAndCollect(ctx, secret, "SSH secret "+secretName); err != nil {
		errs = append(errs, err)
	}

	// VPCs, subnets, and NADs are kept as part of the template (clones
	// derive network topology from them). Egress gateways are deleted
	// since template VMs are halted and don't need internet.
	if build.Status.Network != nil {
		for _, vpcName := range build.Status.Network.VPCsCreated {
			gwName := vpcName + "-egress"
			if err := network.DeleteEgressGateway(ctx, t.Client, gwName, buildNS); err != nil {
				log.FromContext(ctx).Error(err, "Failed to delete egress gateway", "gateway", gwName)
				errs = append(errs, fmt.Errorf("deleting egress gateway %s: %w", gwName, err))
			}
		}
	}

	return stderrors.Join(errs...)
}

// deleteAndCollect deletes obj, treating "already gone" as success, and returns a
// logged, wrapped error otherwise — the shared shape behind
// cleanupEphemeralResources' delete call sites.
func (t *TemplateProvisioner) deleteAndCollect(ctx context.Context, obj client.Object, desc string) error {
	if err := t.Client.Delete(ctx, obj); err != nil && !errors.IsNotFound(err) {
		log.FromContext(ctx).Error(err, "Failed to delete "+desc)
		return fmt.Errorf("deleting %s: %w", desc, err)
	}
	return nil
}

// convertToTemplate patches a halted build VM in-place to become a template VM.
// The domain spec (firmware, features, CPU, memory, devices) is preserved as-is.
// Only instance-specific fields are stripped: volumes are swapped to the output
// PVC, cloud-init userData is removed (networkData kept), ISOs are dropped,
// networks get placeholder NAD references, and build-time annotations are cleared.
// Returns true if the VM was converted, false if already a template.
func (t *TemplateProvisioner) convertToTemplate(ctx context.Context, build *v1alpha1.VirtualMachineBuild, namespace, vmName, pvcName string, diskClaims map[string]string, vmSpec *v1alpha1.BuildVM, topoAnnotation string) (bool, error) {
	// KubeVirt's VM controller writes status fields on the VM frequently
	// during the build (e.g. ready, printableStatus, observedGeneration). A
	// single get-mutate-update can lose the optimistic-concurrency race; the
	// previous build phase had succeeded but the build was reported as
	// Failed because of this. Re-fetch and re-apply on conflict.
	var converted bool
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vm := &unstructured.Unstructured{}
		vm.SetGroupVersionKind(schema.GroupVersionKind{
			Group: groupKubeVirt, Version: "v1", Kind: kindVirtualMachine,
		})
		if err := t.Client.Get(ctx, types.NamespacedName{Name: vmName, Namespace: namespace}, vm); err != nil {
			return fmt.Errorf("getting build VM: %w", err)
		}

		// Own the efivars PVC by this VM now that the VM is known to exist (it cannot
		// be set at PVC-creation time in ensureEFIPVC; also patched earlier, in
		// VMBooter.HandleVM, as soon as the VM first exists — this is a defensive
		// backstop, not the only chance). Idempotent, so safe to run on every
		// reconcile including the already-converted short-circuit below. Best-effort:
		// this is a resilience measure, not core conversion logic, and must not turn a
		// transient error into a permanently failed build (see ownEFIPVCByVMBestEffort).
		ownEFIPVCByVMBestEffort(ctx, t.Client, namespace, efiPVCName(BuildID(build), vmSpec.Name), vm)

		// Already converted — idempotent. A prior retry attempt may have
		// succeeded server-side even when the local Update returned
		// conflict, so this also short-circuits that case cleanly.
		existingLabels := vm.GetLabels()
		if existingLabels != nil && existingLabels[LabelComponent] == componentTemplate {
			converted = false
			return nil
		}

		// --- VM-level metadata ---

		labels := map[string]string{
			LabelBuildID:        BuildID(build),
			LabelOS:             OSForShell(vmSpec.Communicator.Shell),
			clone.LabelVMName:   vmSpec.Name,
			LabelBuild:          build.Name,
			LabelBuildNamespace: build.Namespace,
			LabelComponent:      componentTemplate,
		}
		vm.SetLabels(labels)

		annotations := vm.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		if topoAnnotation != "" {
			annotations[clone.AnnotationNetworkTopology] = topoAnnotation
		}
		// Reset compute to the base spec and record it. The build VM ran with
		// the buildOverrides resources and the build overcommit ratio; clones
		// must inherit the base vCPU count and guest memory instead, and derive
		// their pod requests from the declared-resource annotations. cpu and
		// memory are required by the API; the guard only protects against a
		// malformed spec reaching this phase.
		if !vmSpec.Resources.CPU.IsZero() && !vmSpec.Resources.Memory.IsZero() {
			annotations[clone.AnnotationDeclaredCPU] = vmSpec.Resources.CPU.String()
			annotations[clone.AnnotationDeclaredMemory] = vmSpec.Resources.Memory.String()
			if err := unstructured.SetNestedField(vm.Object, cpuCores(vmSpec.Resources.CPU),
				"spec", "template", "spec", "domain", "cpu", "cores"); err != nil {
				return fmt.Errorf("setting template cores: %w", err)
			}
			if err := clone.SetResourceRequests(vm, vmSpec.Resources.CPU, vmSpec.Resources.Memory,
				clone.Overcommit{CPURatio: 1, MemoryRatio: 1}); err != nil {
				return fmt.Errorf("setting template resources: %w", err)
			}
		}
		vm.SetAnnotations(annotations)

		// --- spec-level ---

		_ = unstructured.SetNestedField(vm.Object, "Halted", "spec", "runStrategy")
		unstructured.RemoveNestedField(vm.Object, "spec", "running")

		// --- VMI template metadata ---

		// Clear VMI annotations (KubeOVN provider annotations, etc.) but
		// regenerate the hook sidecar annotation so clones use custom OVMF
		// firmware. Floppy injection is gated purely by floppy.img's presence
		// on the efivars PVC (see cmd/sidecar/main.go), and
		// EnsureFloppyCleanup has already deleted that file from this PVC
		// during CapturingDisks — before this build ever reaches
		// TemplateProvisioning — so there's no floppy signal left to forward
		// into the template regardless of what this annotation contains.
		const hookAnnotation = "hooks.kubevirt.io/hookSidecars"
		hookJSON, err := BuildHookSidecarsAnnotation(BuildID(build), vmSpec)
		if err != nil {
			return fmt.Errorf("building template hook sidecar annotation: %w", err)
		}
		newVMIAnnotations := map[string]any{}
		if hookJSON != "" {
			newVMIAnnotations[hookAnnotation] = hookJSON
		}
		_ = unstructured.SetNestedField(vm.Object, newVMIAnnotations, "spec", "template", "metadata", "annotations")

		// Update VMI labels.
		vmiLabels := map[string]any{
			LabelBuildID:      BuildID(build),
			LabelOS:           OSForShell(vmSpec.Communicator.Shell),
			clone.LabelVMName: vmSpec.Name,
			LabelBuild:        build.Name,
			LabelComponent:    componentTemplate,
		}
		_ = unstructured.SetNestedField(vm.Object, vmiLabels, "spec", "template", "metadata", "labels")

		// --- VMI template spec ---

		// Remove build-time pod affinity.
		unstructured.RemoveNestedField(vm.Object, "spec", "template", "spec", "affinity")

		// Rebuild volumes: boot disk → output PVC, additional data disks →
		// their own captured output PVC, cloud-init → networkData only, drop ISOs.
		t.rebuildVolumes(vm, BuildID(build), vmSpec.Name, pvcName, BootDisk(vmSpec).Name, diskClaims)

		// Rebuild disks: keep data disks, drop ISOs/CDROMs and pin the boot
		// order to the boot disk so extra data disks can't steal the boot.
		t.rebuildDisks(vm, BootDisk(vmSpec).Name)

		// Replace networks with template placeholders.
		t.rebuildNetworks(vm, build, vmSpec)

		if err := t.Client.Update(ctx, vm); err != nil {
			// RetryOnConflict will retry IsConflict; other errors propagate.
			return err
		}
		converted = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("updating VM to template: %w", err)
	}
	return converted, nil
}

// rebuildVolumes replaces volumes on the VM:
//   - boot disk: source dataVolume → captured output PVC (pvcName)
//   - additional data disks: source dataVolume → their own captured output
//     PVC (diskClaims[volume name], falling back to BuildNameForOutputDiskDV),
//     the same capture step the boot disk gets, so their content also
//     survives cleanupEphemeralResources
//   - cloudinit: strip userData, keep networkData (or remove if no NICs)
//   - ISOs: removed
func (t *TemplateProvisioner) rebuildVolumes(vm *unstructured.Unstructured, buildID, vmName, pvcName, bootDiskName string, diskClaims map[string]string) {
	volumes, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "volumes")

	var kept []any
	for _, v := range volumes {
		vol, ok := v.(map[string]any)
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(vol, "name")

		// Drop ISO volumes (iso0, iso1, ...). The boot disk and additional data
		// disks are dataVolume-backed at this point, so only ISOs are PVC-backed.
		if _, hasPVC := vol["persistentVolumeClaim"]; hasPVC && name != bootDiskName {
			continue
		}

		// Disk volumes are dataVolume-backed during the build; swap each to a
		// persistentVolumeClaim reference for the template.
		if _, hasDV := vol[fieldDataVolume]; hasDV {
			delete(vol, "dataVolume")
			if name == bootDiskName {
				// Boot disk → captured output PVC.
				vol["persistentVolumeClaim"] = map[string]any{
					fieldClaimName: pvcName,
				}
			} else {
				// Additional data disk → its own captured output PVC.
				claim := diskClaims[name]
				if claim == "" {
					claim = BuildNameForOutputDiskDV(buildID, vmName, name)
				}
				vol["persistentVolumeClaim"] = map[string]any{
					fieldClaimName: claim,
				}
			}
			kept = append(kept, vol)
			continue
		}

		// Cloud-init: strip userData, keep networkData.
		if ciData, hasCI := vol["cloudInitNoCloud"]; hasCI {
			ci, ok := ciData.(map[string]any)
			if !ok {
				continue
			}
			delete(ci, "userData")
			// If no networkData remains, drop the entire cloud-init volume.
			if _, hasND := ci["networkData"]; !hasND {
				continue
			}
			vol["cloudInitNoCloud"] = ci
			kept = append(kept, vol)
			continue
		}

		// Keep anything else (e.g. extra data disks).
		kept = append(kept, vol)
	}

	_ = unstructured.SetNestedSlice(vm.Object, kept, "spec", "template", "spec", "volumes")
}

// rebuildDisks removes ISO cdrom entries, drops disks whose volumes were
// removed, and pins bootOrder=1 on the boot disk (clearing it elsewhere) so
// the firmware boots the OS disk even when extra data disks are attached.
func (t *TemplateProvisioner) rebuildDisks(vm *unstructured.Unstructured, bootDiskName string) {
	disks, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "domain", "devices", "disks")

	// Collect remaining volume names for reference.
	volumes, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "volumes")
	volNames := make(map[string]bool, len(volumes))
	for _, v := range volumes {
		if vol, ok := v.(map[string]any); ok {
			if name, _, _ := unstructured.NestedString(vol, "name"); name != "" {
				volNames[name] = true
			}
		}
	}

	var kept []any
	for _, d := range disks {
		disk, ok := d.(map[string]any)
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(disk, "name")

		// Drop disks whose volume was removed (ISOs).
		if !volNames[name] {
			continue
		}

		// Pin the boot order to the boot disk; clear it on every other
		// disk so an attached data disk (e.g. a usb drive) can't be picked
		// first and drop the firmware into the EFI shell.
		if name == bootDiskName {
			disk["bootOrder"] = int64(1)
		} else {
			delete(disk, "bootOrder")
		}

		kept = append(kept, disk)
	}

	_ = unstructured.SetNestedSlice(vm.Object, kept, "spec", "template", "spec", "domain", "devices", "disks")
}

// rebuildNetworks resets both the networks and interfaces arrays on a
// template VM to match the BASE spec's NIC list. Downstream builds may
// rename NICs via buildOverrides (e.g. eth0 -> nic1), which mutates the
// running VMI but must not bake into the template - clones inherit from
// the base, so the template needs the base names. Rebuilding only one
// array would leave them out of sync and KubeVirt's validator rejects
// the update ("interfaces[N].name 'X' not found" in networks).
func (t *TemplateProvisioner) rebuildNetworks(vm *unstructured.Unstructured, build *v1alpha1.VirtualMachineBuild, vmSpec *v1alpha1.BuildVM) {
	if vmSpec == nil || len(vmSpec.NICs) == 0 {
		return // pod network with masquerade — no changes needed
	}

	networks := make([]any, 0, len(vmSpec.NICs))
	interfaces := make([]any, 0, len(vmSpec.NICs))
	for _, nic := range vmSpec.NICs {
		networks = append(networks, map[string]any{
			fieldName: nic.Name,
			"multus": map[string]any{
				"networkName": fmt.Sprintf("__template__/%s-nad", nic.Subnet),
			},
		})
		iface := map[string]any{
			fieldName: nic.Name,
		}
		// Bake the same binding the live VM uses so clones inherit it:
		// managedTap (no virt-launcher DHCP) for unmanaged subnets, core
		// bridge binding otherwise. See vm.go and featuregates.go.
		if subnetIsUnmanaged(build, nic.Subnet) {
			iface["binding"] = map[string]any{fieldName: kubevirt.UnmanagedBindingName}
		} else {
			iface["bridge"] = map[string]any{}
		}
		if nic.Model != "" {
			iface["model"] = nic.Model
		}
		if nic.MAC != "" {
			iface["macAddress"] = nic.MAC
		}
		if nic.Slot != 0 {
			iface["pciAddress"] = pciAddressForSlot(nic.Slot)
		}
		interfaces = append(interfaces, iface)
	}
	_ = unstructured.SetNestedSlice(vm.Object, networks, "spec", "template", "spec", "networks")
	_ = unstructured.SetNestedSlice(vm.Object, interfaces, "spec", "template", "spec", "domain", "devices", "interfaces")
}

// buildNetworkTopology serializes the build's network topology to JSON for
// embedding as an annotation on template VMs.
func (t *TemplateProvisioner) buildNetworkTopology(build *v1alpha1.VirtualMachineBuild) string {
	if build.Spec.Network == nil || len(build.Spec.Network.Subnets) == 0 {
		return ""
	}

	topo := clone.NetworkTopology{
		VMNICs: make(map[string][]clone.TopologyNIC),
	}

	for _, vpc := range build.Spec.Network.VPCs {
		topo.VPCs = append(topo.VPCs, clone.TopologyVPC{
			Name:     vpc.Name,
			Internet: vpc.Internet,
		})
	}
	for _, subnet := range build.Spec.Network.Subnets {
		topo.Subnets = append(topo.Subnets, clone.TopologySubnet{
			Name:      subnet.Name,
			VPC:       subnet.VPC,
			CIDR:      subnet.CIDR,
			DHCP:      subnet.DHCP,
			DNS:       subnet.DNS,
			Unmanaged: subnet.Unmanaged,
		})
	}
	// Use base spec NICs, not effectiveVMNICs — clones inherit this topology.
	for _, vm := range build.Spec.VMs {
		var nics []clone.TopologyNIC
		for _, nic := range vm.NICs {
			nics = append(nics, clone.TopologyNIC{
				Name:   nic.Name,
				Subnet: nic.Subnet,
				IP:     nic.IP,
				MAC:    nic.MAC,
			})
		}
		if len(nics) > 0 {
			topo.VMNICs[vm.Name] = nics
		}
	}

	data, err := json.Marshal(topo)
	if err != nil {
		return ""
	}
	return string(data)
}

// vmBuildStatus returns the status entry of the named build VM, or nil.
func vmBuildStatus(build *v1alpha1.VirtualMachineBuild, vmName string) *v1alpha1.VMBuildStatus {
	for i := range build.Status.VMStatuses {
		if build.Status.VMStatuses[i].Name == vmName {
			return &build.Status.VMStatuses[i]
		}
	}
	return nil
}

// recordedOutputs returns the set of "namespace/name" output DVs that
// DiskCapturer recorded for a VM (boot and secondary disks).
func recordedOutputs(build *v1alpha1.VirtualMachineBuild, vmName string) map[string]bool {
	out := map[string]bool{}
	st := vmBuildStatus(build, vmName)
	if st == nil {
		return out
	}
	if st.OutputDataVolume != "" {
		out[st.OutputDataVolume] = true
	}
	for _, d := range st.OutputDataVolumes {
		out[d.DataVolume] = true
	}
	return out
}

// outputClaims returns the PVC names the template VM must use: the boot
// disk's, and each secondary disk's keyed by disk (volume) name. They come
// from the outputs DiskCapturer recorded in status (the "-out-" copy, or the
// build disk itself when it was kept). If status has no entry, the "-out-"
// names are used, as before the capture method switch.
func outputClaims(build *v1alpha1.VirtualMachineBuild, vmSpec *v1alpha1.BuildVM) (string, map[string]string) {
	boot := BuildNameForOutputDV(BuildID(build), vmSpec.Name)
	disks := map[string]string{}
	st := vmBuildStatus(build, vmSpec.Name)
	if st == nil {
		return boot, disks
	}
	if _, name, err := parseNamespacedName(st.OutputDataVolume); err == nil && name != "" {
		boot = name
	}
	for _, d := range st.OutputDataVolumes {
		if _, name, err := parseNamespacedName(d.DataVolume); err == nil && name != "" {
			disks[d.Name] = name
		}
	}
	return boot, disks
}
