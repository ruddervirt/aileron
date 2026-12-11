// SPDX-License-Identifier: GPL-3.0-only

package clone

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"
	"strings"
	"time"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
	"github.com/ruddervirt/aileron/internal/network"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const EFIVarsVolumeName = "efivars"

// Default limits for a clone PVC that stays Pending. See PVCTimeouts.
const (
	DefaultPVCStartTimeout     = 10 * time.Minute
	DefaultPVCProvisionTimeout = 10 * time.Minute
)

// PVCTimeouts bounds how long a clone PVC may stay Pending with a healthy
// snapshot before the clone is failed instead of retried forever. Time the PVC
// spends in the CSI provisioner's work queue is measured separately from time
// spent provisioning, so a slow but healthy burst does not look stuck.
type PVCTimeouts struct {
	// Start bounds the time from PVC creation to the provisioner's first
	// "Provisioning" event: a backstop for a PVC that is never picked up.
	// Zero means DefaultPVCStartTimeout.
	Start time.Duration
	// Provision bounds the time from the first "Provisioning" event to Bound.
	// Zero means DefaultPVCProvisionTimeout.
	Provision time.Duration
}

func (t PVCTimeouts) start() time.Duration {
	if t.Start > 0 {
		return t.Start
	}
	return DefaultPVCStartTimeout
}

func (t PVCTimeouts) provision() time.Duration {
	if t.Provision > 0 {
		return t.Provision
	}
	return DefaultPVCProvisionTimeout
}

// EventInvolvedObjectNameField indexes core/v1 Events by involvedObject.name, so
// the PVC check can list one PVC's events from the cache.
const EventInvolvedObjectNameField = "involvedObject.name"

// IndexEventByInvolvedObjectName is the IndexerFunc for EventInvolvedObjectNameField.
func IndexEventByInvolvedObjectName(obj client.Object) []string {
	ev, ok := obj.(*corev1.Event)
	if !ok || ev.InvolvedObject.Name == "" {
		return nil
	}
	return []string{ev.InvolvedObject.Name}
}

// Event reasons the external CSI provisioner (sig-storage-lib-external-provisioner)
// records on a PVC. The PV controller also records ProvisioningFailed (for example
// for a missing StorageClass).
const (
	eventReasonProvisioning       = "Provisioning"
	eventReasonProvisioningFailed = "ProvisioningFailed"
)

// permanentProvisioningErrors are ProvisioningFailed message fragments that a
// retry cannot fix. A PVC that reports one fails its clone at once.
var permanentProvisioningErrors = []string{
	"code = InvalidArgument",
	"code = Unimplemented",
	"code = OutOfRange",
	"is less than the size", // requested size smaller than the source snapshot
	`storageclass.storage.k8s.io "`,
}

func isPermanentProvisioningError(msg string) bool {
	for _, frag := range permanentProvisioningErrors {
		if !strings.Contains(msg, frag) {
			continue
		}
		// A missing StorageClass is permanent; other StorageClass errors are not.
		if strings.HasPrefix(frag, "storageclass") && !strings.Contains(msg, "not found") {
			continue
		}
		return true
	}
	return false
}

// ErrSnapshotUnusable marks a terminal clone-volume provisioning failure: the
// VolumeSnapshot data source is missing or being deleted, or the PVC cannot
// provision (stuck Pending). The reconciler fails the clone fast on this error
// instead of leaving a PVC to spin forever.
var ErrSnapshotUnusable = stderrors.New("clone volume cannot be provisioned")

// IsSnapshotUnusable reports whether err (or anything it wraps) is ErrSnapshotUnusable.
func IsSnapshotUnusable(err error) bool {
	return stderrors.Is(err, ErrSnapshotUnusable)
}

// VolumeManager handles volume provisioning for clone operations.
type VolumeManager struct {
	Client client.Client
	// Timeouts bounds Pending clone PVCs. Zero fields use the defaults.
	Timeouts PVCTimeouts
}

// CloneVMName derives the cloned VM's name from the cloneID and the short VM
// name (BuildVM.spec.name). The short name is read from the template VM's
// ruddervirt.io/vm label by the caller, so this function does no string parsing
// on the template's own name.
//
// Example: cloneID="cl-abc", vmShortName="builder" → "cl-abc-builder".
func CloneVMName(cloneID, vmShortName string) string {
	return truncateName(cloneID + "-" + vmShortName)
}

// CloneDiskPVCName derives the destination PVC name for a cloned disk. It is
// unique per (clone, VM, volume) so a multi-disk VM does not collide every disk
// onto a single name — efivars and additional data disks all follow this scheme.
func CloneDiskPVCName(cloneID, vmShortName, volumeName string) string {
	return truncateName(fmt.Sprintf("%s-%s-%s", cloneID, vmShortName, volumeName))
}

// templateVMShortName returns the short VM name stored in the template VM's
// ruddervirt.io/vm label. Returns an empty string if the label is absent, which
// the caller should treat as a provisioning bug in the build layer.
func templateVMShortName(vm *unstructured.Unstructured) string {
	return vm.GetLabels()[LabelVMName]
}

// EnsureClonePVC creates a PVC from a snapshot directly in the clone namespace.
// Since template and clone share the same namespace, no cross-namespace PV
// transfer is needed. owner is the clone's VirtualMachineNamespace CR, set as the
// PVC's controller owner so deleting the clone root garbage-collects its storage.
//
// When expiresAt is non-nil, it is stamped as the ruddervirt.io/expires-at
// annotation — the same value stamped onto the clone's VMs (see EnsureVMs) — so
// that if this PVC is ever orphaned by a clone deletion that bypasses normal
// teardown (e.g. a force-delete that skips the finalizer sweep), pvc_reaper.go
// has a trustworthy, PVC-local signal for whether it is safe to reclaim.
//
// The snapshot data source is validated before the PVC is created and re-checked
// while the PVC stays Pending: a missing or terminating snapshot (or a PVC that
// cannot provision) returns ErrSnapshotUnusable so the clone fails fast instead of
// emitting a perpetually-Pending PVC.
func (v *VolumeManager) EnsureClonePVC(ctx context.Context, cloneID string, state *v1alpha1.CloneVolumeStatus, cloneNamespace string, owner *v1alpha1.VirtualMachineNamespace, expiresAt *metav1.Time) (bool, error) {
	logger := log.FromContext(ctx)

	if state.PersistentVolumeClaimName == "" {
		if state.SourceVMShortName == "" {
			return false, fmt.Errorf("volume %s has no sourceVmShortName — template VM is missing the %s label",
				state.VolumeName, LabelVMName)
		}
		state.PersistentVolumeClaimName = CloneDiskPVCName(cloneID, state.SourceVMShortName, state.VolumeName)
	}

	pvcName := state.PersistentVolumeClaimName

	// Check if PVC already exists.
	existing := &corev1.PersistentVolumeClaim{}
	err := v.Client.Get(ctx, types.NamespacedName{Name: pvcName, Namespace: cloneNamespace}, existing)
	if err == nil {
		return v.reconcileExistingClonePVC(ctx, state, cloneNamespace, existing)
	}
	if !errors.IsNotFound(err) {
		return false, fmt.Errorf("checking clone PVC %s: %w", pvcName, err)
	}

	// PVC does not exist yet. Validate the snapshot source before creating a PVC
	// that could only ever spin against a dead/terminating snapshot.
	_, ready, terminal, err := snapshotRestoreState(ctx, v.Client, state.SnapshotName, cloneNamespace)
	if err != nil {
		return false, fmt.Errorf("validating snapshot %s: %w", state.SnapshotName, err)
	}
	if terminal {
		return false, fmt.Errorf("%w: snapshot %q for volume %s is missing or being deleted",
			ErrSnapshotUnusable, state.SnapshotName, state.VolumeName)
	}
	if !ready {
		// Snapshot exists but has not finished readying — requeue, do not create yet.
		return false, nil
	}

	storageReq := state.RequestedStorage
	if storageReq == "" {
		storageReq = "10Gi"
	}

	apiGroup := groupSnapshot
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pvcName,
			Namespace: cloneNamespace,
			Labels: map[string]string{
				labelClone:    cloneID,
				labelSourceVM: state.SourceVMName,
			},
			Annotations: map[string]string{
				"cdi.kubevirt.io/storage.contentType": "kubevirt",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(storageReq),
				},
			},
			DataSource: &corev1.TypedLocalObjectReference{
				APIGroup: &apiGroup,
				Kind:     "VolumeSnapshot",
				Name:     state.SnapshotName,
			},
		},
	}
	if state.StorageClassName != "" {
		pvc.Spec.StorageClassName = &state.StorageClassName
	}
	if expiresAt != nil {
		pvc.Annotations[v1alpha1.AnnotationExpiresAt] = expiresAt.UTC().Format(time.RFC3339)
	}
	// Own the PVC by the clone's VirtualMachineNamespace CR (same namespace as the
	// PVC), so k8s garbage-collects it with the clone root. A reference to the
	// VirtualMachineClone CR could be cross-namespace, which GC treats as an absent
	// owner and would delete the PVC immediately — so we deliberately do not use it.
	if ref := vmnsOwnerReference(owner); ref != nil {
		pvc.OwnerReferences = []metav1.OwnerReference{*ref}
	}

	if err := v.Client.Create(ctx, pvc); err != nil {
		if errors.IsAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("creating clone PVC: %w", err)
	}

	logger.Info("Created clone PVC from snapshot", "pvc", pvcName, "snapshot", state.SnapshotName)
	return false, nil
}

// reconcileExistingClonePVC inspects a clone PVC that already exists. A Bound PVC is
// verified to sit on aileron-provisioned storage (guarding against a stray Available
// PV being statically adopted). A still-Pending PVC is checked against its snapshot
// source and the provisioner's progress so it can never spin forever.
func (v *VolumeManager) reconcileExistingClonePVC(ctx context.Context, state *v1alpha1.CloneVolumeStatus, cloneNamespace string, pvc *corev1.PersistentVolumeClaim) (bool, error) {
	logger := log.FromContext(ctx)

	if pvc.Status.Phase == corev1.ClaimBound {
		foreign, err := v.boundToForeignPV(ctx, state, pvc)
		if err != nil {
			return false, err
		}
		if foreign {
			// The PVC statically adopted a PV that aileron did not provision — the
			// snapshot dataSource was silently dropped, so it holds wrong/empty data
			// and hijacks unrelated storage. Delete the PVC to release that PV; it
			// becomes Released (not Available), so it will not be re-adopted, and
			// dynamic provisioning from the snapshot proceeds on the next create.
			logger.Info("Clone PVC bound to a foreign PV; releasing and recreating",
				"pvc", pvc.Name, "pv", pvc.Spec.VolumeName, "expectedDriver", state.CSIDriver)
			if err := v.Client.Delete(ctx, pvc); err != nil && !errors.IsNotFound(err) {
				return false, fmt.Errorf("deleting mis-bound clone PVC %s: %w", pvc.Name, err)
			}
			return false, nil
		}
		state.Phase = v1alpha1.CloneVolumePhasePVCBound
		state.Message = ""
		return true, nil
	}

	// Still Pending. If the snapshot source has since gone or started terminating,
	// fail fast rather than let the PVC retry provisioning forever.
	_, _, terminal, err := snapshotRestoreState(ctx, v.Client, state.SnapshotName, cloneNamespace)
	if err != nil {
		return false, fmt.Errorf("validating snapshot %s: %w", state.SnapshotName, err)
	}
	if terminal {
		return false, fmt.Errorf("%w: snapshot %q for volume %s is missing or being deleted",
			ErrSnapshotUnusable, state.SnapshotName, state.VolumeName)
	}

	return v.checkPendingPVC(ctx, state, pvc)
}

// provisioningSignals summarizes the provisioner's events on one PVC.
type provisioningSignals struct {
	started   time.Time // earliest "Provisioning" event; zero if none
	lastError string    // newest ProvisioningFailed message; "" if none
	permanent string    // a ProvisioningFailed message no retry can fix; "" if none
}

// readProvisioningSignals reads the events recorded on pvc. Events of an earlier
// PVC with the same name are ignored (matched by UID).
func (v *VolumeManager) readProvisioningSignals(ctx context.Context, pvc *corev1.PersistentVolumeClaim) (provisioningSignals, error) {
	var sig provisioningSignals
	events := &corev1.EventList{}
	if err := v.Client.List(ctx, events, client.InNamespace(pvc.Namespace),
		client.MatchingFields{EventInvolvedObjectNameField: pvc.Name}); err != nil {
		return sig, fmt.Errorf("listing events for PVC %s: %w", pvc.Name, err)
	}
	var lastErrorAt time.Time
	for i := range events.Items {
		ev := &events.Items[i]
		if ev.InvolvedObject.Kind != "PersistentVolumeClaim" || (pvc.UID != "" && ev.InvolvedObject.UID != pvc.UID) {
			continue
		}
		first, last := eventTimes(ev)
		switch ev.Reason {
		case eventReasonProvisioning:
			if sig.started.IsZero() || first.Before(sig.started) {
				sig.started = first
			}
		case eventReasonProvisioningFailed:
			if sig.lastError == "" || last.After(lastErrorAt) {
				sig.lastError, lastErrorAt = ev.Message, last
			}
			if isPermanentProvisioningError(ev.Message) {
				sig.permanent = ev.Message
			}
		}
	}
	return sig, nil
}

// eventTimes returns when an (possibly aggregated) event first and last occurred.
func eventTimes(ev *corev1.Event) (first, last time.Time) {
	switch {
	case !ev.FirstTimestamp.IsZero():
		first = ev.FirstTimestamp.Time
	case !ev.EventTime.IsZero():
		first = ev.EventTime.Time
	default:
		first = ev.CreationTimestamp.Time
	}
	last = first
	if !ev.LastTimestamp.IsZero() {
		last = ev.LastTimestamp.Time
	}
	if ev.Series != nil && !ev.Series.LastObservedTime.IsZero() {
		last = ev.Series.LastObservedTime.Time
	}
	return first, last
}

// checkPendingPVC decides whether a Pending clone PVC (with a healthy snapshot)
// is still progressing. It fails on a permanent provisioning error, on a PVC the
// provisioner never picks up within Timeouts.Start, and on a PVC that does not
// bind within Timeouts.Provision of the provisioner starting on it. Time spent
// waiting in the provisioner's queue does not count against Timeouts.Provision.
func (v *VolumeManager) checkPendingPVC(ctx context.Context, state *v1alpha1.CloneVolumeStatus, pvc *corev1.PersistentVolumeClaim) (bool, error) {
	sig, err := v.readProvisioningSignals(ctx, pvc)
	if err != nil {
		return false, err
	}
	if sig.permanent != "" {
		return false, fmt.Errorf("%w: PVC %s for volume %s failed to provision: %s",
			ErrSnapshotUnusable, pvc.Name, state.VolumeName, sig.permanent)
	}

	lastErr := ""
	if sig.lastError != "" {
		lastErr = " (last error: " + sig.lastError + ")"
	}
	if sig.started.IsZero() {
		state.Message = "waiting for the storage provisioner to start"
		if limit := v.Timeouts.start(); !pvc.CreationTimestamp.IsZero() && time.Since(pvc.CreationTimestamp.Time) > limit {
			return false, fmt.Errorf("%w: PVC %s for volume %s: the storage provisioner did not start within %s%s",
				ErrSnapshotUnusable, pvc.Name, state.VolumeName, limit, lastErr)
		}
		return false, nil
	}

	state.Message = "storage provisioner is provisioning the volume"
	if limit := v.Timeouts.provision(); time.Since(sig.started) > limit {
		return false, fmt.Errorf("%w: PVC %s for volume %s is still Pending %s after the storage provisioner started%s",
			ErrSnapshotUnusable, pvc.Name, state.VolumeName, limit, lastErr)
	}
	return false, nil
}

// boundToForeignPV reports whether a Bound clone PVC sits on a PV that aileron did
// not dynamically provision from the expected CSI driver. Such a PV was statically
// adopted (a stray Available PV picked up because static binding beats dynamic
// provisioning and capacity match is >=, not =).
func (v *VolumeManager) boundToForeignPV(ctx context.Context, state *v1alpha1.CloneVolumeStatus, pvc *corev1.PersistentVolumeClaim) (bool, error) {
	// Without an expected driver or a bound PV name we cannot judge — treat as legit.
	if state.CSIDriver == "" || pvc.Spec.VolumeName == "" {
		return false, nil
	}
	pv := &corev1.PersistentVolume{}
	if err := v.Client.Get(ctx, types.NamespacedName{Name: pvc.Spec.VolumeName}, pv); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("getting bound PV %s: %w", pvc.Spec.VolumeName, err)
	}
	// A PV dynamically provisioned by the CSI driver carries a CSI source with that
	// driver (and the pv.kubernetes.io/provisioned-by annotation). A foreign PV
	// (hostPath/NFS/a different CSI/a hand-made volume from another app) won't match.
	if pv.Spec.CSI != nil && pv.Spec.CSI.Driver == state.CSIDriver {
		return false, nil
	}
	if pv.Annotations["pv.kubernetes.io/provisioned-by"] == state.CSIDriver {
		return false, nil
	}
	return true, nil
}

// vmnsOwnerReference builds a controller owner reference to the clone's
// VirtualMachineNamespace CR. Returns nil when the owner is absent or has no UID
// (nothing to own to) so PVC creation still proceeds.
func vmnsOwnerReference(owner *v1alpha1.VirtualMachineNamespace) *metav1.OwnerReference {
	if owner == nil || owner.UID == "" {
		return nil
	}
	controller := true
	blockOwnerDeletion := true
	return &metav1.OwnerReference{
		APIVersion:         v1alpha1.GroupVersion.String(),
		Kind:               "VirtualMachineNamespace",
		Name:               owner.Name,
		UID:                owner.UID,
		Controller:         &controller,
		BlockOwnerDeletion: &blockOwnerDeletion,
	}
}

// RewireVMVolumes updates a cloned VM's volume references from DataVolume to PVC.
func RewireVMVolumes(vm *unstructured.Unstructured, volumeStates []v1alpha1.CloneVolumeStatus) error {
	vmName := vm.GetName()
	volumes, found, err := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "volumes")
	if err != nil || !found {
		return nil
	}

	// Build lookup: volume name -> dest PVC name for this VM.
	pvcByVolume := make(map[string]string)
	for _, state := range volumeStates {
		if state.SourceVMName == vmName && state.PersistentVolumeClaimName != "" {
			pvcByVolume[state.VolumeName] = state.PersistentVolumeClaimName
		}
	}

	changed := false
	for i, vol := range volumes {
		volMap, ok := vol.(map[string]any)
		if !ok {
			continue
		}
		volName, _, _ := unstructured.NestedString(volMap, "name")
		destPVC, ok := pvcByVolume[volName]
		if !ok {
			continue
		}

		// Remove dataVolume reference and replace with persistentVolumeClaim.
		delete(volMap, "dataVolume")
		volMap[fieldPersistentVolumeClaim] = map[string]any{
			fieldClaimName: destPVC,
		}
		volumes[i] = volMap
		changed = true
	}

	if changed {
		if err := unstructured.SetNestedSlice(vm.Object, volumes, "spec", "template", "spec", "volumes"); err != nil {
			return fmt.Errorf("setting volumes on VM %s: %w", vmName, err)
		}
	}

	// Also handle dataVolumeTemplates — remove them since we use PVCs directly.
	unstructured.RemoveNestedField(vm.Object, "spec", "dataVolumeTemplates")

	return nil
}

// pinBootDiskOrder sets bootOrder=1 on the first hard disk and clears bootOrder
// on every other disk, so the firmware boots the OS disk regardless of how many
// data disks (e.g. usb drives) are attached. CDROMs are dropped during template
// conversion, so the first "disk"-type entry is the boot disk.
func pinBootDiskOrder(vm *unstructured.Unstructured) error {
	disks, found, err := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "domain", "devices", "disks")
	if err != nil || !found {
		return err
	}

	pinned := false
	for i, d := range disks {
		disk, ok := d.(map[string]any)
		if !ok {
			continue
		}
		_, isDisk := disk["disk"]
		if isDisk && !pinned {
			disk["bootOrder"] = int64(1)
			pinned = true
		} else {
			delete(disk, "bootOrder")
		}
		disks[i] = disk
	}

	return unstructured.SetNestedSlice(vm.Object, disks, "spec", "template", "spec", "domain", "devices", "disks")
}

// ensureVirtualMachine creates a cloned VM in the destination namespace.
func ensureVirtualMachine(ctx context.Context, c client.Client, templateVM *unstructured.Unstructured, cloneID, cloneNamespace, source string, volumeStates []v1alpha1.CloneVolumeStatus, networkTopo *NetworkTopology, ageAnchor, expiresAt *metav1.Time, sched VMScheduling) error {
	logger := log.FromContext(ctx)
	templateVMName := templateVM.GetName()
	vmShortName := templateVMShortName(templateVM)
	if vmShortName == "" {
		return fmt.Errorf("template VM %s is missing the %s label — clone cannot derive a target name",
			templateVMName, LabelVMName)
	}
	cloneVMName := CloneVMName(cloneID, vmShortName)

	// Check if VM already exists.
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(vmGVK)
	err := c.Get(ctx, types.NamespacedName{Name: cloneVMName, Namespace: cloneNamespace}, existing)
	if err == nil {
		return nil
	}
	if !errors.IsNotFound(err) {
		return fmt.Errorf("checking VM %s: %w", cloneVMName, err)
	}

	// Deep copy and sanitize the template VM.
	// Rewire volumes and networks BEFORE renaming so that lookups
	// by template VM name (state.SourceVMName, topo.VMNICs) still work.
	vm := templateVM.DeepCopy()
	vm.SetResourceVersion("")
	vm.SetUID("")
	vm.SetCreationTimestamp(metav1.Time{})
	vm.SetGeneration(0)
	vm.SetManagedFields(nil)
	delete(vm.Object, "status")

	// Remove the network topology annotation from the clone.
	annotations := vm.GetAnnotations()
	if annotations != nil {
		delete(annotations, AnnotationNetworkTopology)
		vm.SetAnnotations(annotations)
	}

	// Remove owner references.
	vm.SetOwnerReferences(nil)

	// Rewire volumes (uses templateVMName via state.SourceVMName for lookup).
	if err := RewireVMVolumes(vm, volumeStates); err != nil {
		return fmt.Errorf("rewiring volumes for VM %s: %w", cloneVMName, err)
	}

	// Rewire networks (uses templateVMName via vm.GetName() for topo.VMNICs lookup).
	if networkTopo != nil {
		if err := RewireVMNetworks(vm, networkTopo, cloneID, cloneNamespace); err != nil {
			return fmt.Errorf("rewiring networks for VM %s: %w", cloneVMName, err)
		}
	}

	// Unconditionally pin the boot order to the first (boot) disk. Templates
	// provisioned by an older operator have no bootOrder on any disk; that was
	// harmless with a single disk but lets an attached data disk (e.g. a usb
	// drive) be picked first, which drops the firmware into the EFI shell.
	if err := pinBootDiskOrder(vm); err != nil {
		return fmt.Errorf("pinning boot order on VM %s: %w", cloneVMName, err)
	}

	// Derive the pod requests from the template's declared resources and the
	// clone overcommit ratios, so existing templates pick up a ratio change
	// without a rebuild. Also sets the priority class and pod affinity.
	if err := applyCloneScheduling(vm, templateVM, cloneID, sched); err != nil {
		return fmt.Errorf("VM %s: %w", cloneVMName, err)
	}

	// Unconditionally clamp dnsPolicy/dnsConfig. The CRD does not expose these
	// fields, but a template VM could have inherited a leaky pod-DNS config from
	// an older operator version — overwrite regardless so virt-launcher's
	// bridge-mode DHCP fallback has no kube-dns to leak into the guest.
	if err := unstructured.SetNestedField(vm.Object, "None", "spec", "template", "spec", "dnsPolicy"); err != nil {
		return fmt.Errorf("setting dnsPolicy on VM %s: %w", cloneVMName, err)
	}
	if err := unstructured.SetNestedField(vm.Object,
		map[string]any{"nameservers": stringsToAny(cloneVMDNSServers(networkTopo, vmShortName))},
		"spec", "template", "spec", "dnsConfig",
	); err != nil {
		return fmt.Errorf("setting dnsConfig on VM %s: %w", cloneVMName, err)
	}

	// Merge VMI template annotations: always set the hotplug-suppression
	// annotation (i440fx has no PCIe; KubeVirt 1.5+'s hotplug port
	// pre-allocator fails domain define otherwise). Then conditionally add
	// the EFI hook sidecar annotation if the clone has its own EFI vars PVC.
	tmplAnn, _, _ := unstructured.NestedStringMap(vm.Object, "spec", "template", "metadata", "annotations")
	annMap := make(map[string]any, len(tmplAnn)+2)
	for k, v := range tmplAnn {
		annMap[k] = v
	}
	annMap["kubevirt.io/placePCIDevicesOnRootComplex"] = annotationTrue
	for _, state := range volumeStates {
		if state.VolumeName == EFIVarsVolumeName && state.SourceVMName == templateVMName && state.PersistentVolumeClaimName != "" {
			hookJSON, err := hookSidecarsJSON(state.PersistentVolumeClaimName)
			if err != nil {
				return fmt.Errorf("building hook sidecar annotation for VM %s: %w", cloneVMName, err)
			}
			annMap["hooks.kubevirt.io/hookSidecars"] = hookJSON
			break
		}
	}
	_ = unstructured.SetNestedField(vm.Object, annMap, "spec", "template", "metadata", "annotations")

	// NOW rename to clone-scoped name (after rewiring).
	vm.SetName(cloneVMName)
	vm.SetNamespace(cloneNamespace)

	// Replace labels on both VM metadata and pod template. Carry the
	// ruddervirt.io/os label across from the template so the grader can still
	// infer the serial-console protocol from a clone without looking up the
	// template VM.
	labels := map[string]string{
		LabelBuildID:       cloneID,
		labelClone:         cloneID,
		"ruddervirt.io/vm": vmShortName,
		labelSourceVM:      templateVMName,
		labelComponent:     "clone",
	}
	if osLabel := templateVM.GetLabels()["ruddervirt.io/os"]; osLabel != "" {
		labels["ruddervirt.io/os"] = osLabel
	}
	vm.SetLabels(labels)

	// Set the same labels on the VM's pod template so VMIs inherit them.
	podTemplateLabels := map[string]string{
		LabelBuildID:       cloneID,
		labelClone:         cloneID,
		"ruddervirt.io/vm": vmShortName,
		labelComponent:     "clone",
	}
	if osLabel := templateVM.GetLabels()["ruddervirt.io/os"]; osLabel != "" {
		podTemplateLabels["ruddervirt.io/os"] = osLabel
	}
	_ = unstructured.SetNestedStringMap(vm.Object, podTemplateLabels, "spec", "template", "metadata", "labels")

	// Propagate the origin attribution so an external watcher can correlate
	// VM lifecycle events back to the originating request.
	if source != "" {
		vmAnn := vm.GetAnnotations()
		if vmAnn == nil {
			vmAnn = make(map[string]string)
		}
		vmAnn[v1alpha1.AnnotationOrigin] = source
		vm.SetAnnotations(vmAnn)

		vmiAnn, _, _ := unstructured.NestedStringMap(vm.Object, "spec", "template", "metadata", "annotations")
		annMap := make(map[string]any, len(vmiAnn)+1)
		for k, v := range vmiAnn {
			annMap[k] = v
		}
		annMap[v1alpha1.AnnotationOrigin] = source
		_ = unstructured.SetNestedField(vm.Object, annMap, "spec", "template", "metadata", "annotations")
	}

	// Stamp the inherited age anchor so the watchdog deletes this VM at the
	// same wall-clock time the predecessor's would have been deleted.
	if ageAnchor != nil {
		vmAnn := vm.GetAnnotations()
		if vmAnn == nil {
			vmAnn = make(map[string]string)
		}
		vmAnn[v1alpha1.AnnotationAgeAnchor] = ageAnchor.UTC().Format(time.RFC3339)
		vm.SetAnnotations(vmAnn)
	}

	// Stamp the resolved expiry so the watchdog has an explicit, owner-computed
	// deletion trigger instead of inferring eligibility from creationTimestamp.
	if expiresAt != nil {
		vmAnn := vm.GetAnnotations()
		if vmAnn == nil {
			vmAnn = make(map[string]string)
		}
		vmAnn[v1alpha1.AnnotationExpiresAt] = expiresAt.UTC().Format(time.RFC3339)
		vm.SetAnnotations(vmAnn)
	}

	// Cloned VMs are created halted. The user explicitly powers them on
	// via the KubeVirt start subresource once they're ready to use the clone.
	unstructured.RemoveNestedField(vm.Object, "spec", "running")
	if err := unstructured.SetNestedField(vm.Object, "Manual", "spec", "runStrategy"); err != nil {
		return err
	}

	if err := c.Create(ctx, vm); err != nil {
		if errors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("creating cloned VM %s: %w", cloneVMName, err)
	}

	logger.Info("Created cloned VM", "vm", cloneVMName, "namespace", cloneNamespace)
	return nil
}

// EnsureVMs creates all cloned VMs in the destination namespace. When
// ageAnchor is non-nil, the resolved RFC3339 timestamp is stamped as the
// ruddervirt.io/age-anchor annotation on each cloned VM so the watchdog
// uses it instead of the VM's own creationTimestamp for age checks. When
// expiresAt is non-nil, it is stamped as the ruddervirt.io/expires-at
// annotation — the explicit, opt-in deletion trigger the watchdog prefers
// over any age-based heuristic. sched sets each VM's pod requests (clone
// overcommit) and priority class.
func EnsureVMs(ctx context.Context, c client.Client, templateVMs []*unstructured.Unstructured, cloneID, cloneNamespace, source string, volumeStates []v1alpha1.CloneVolumeStatus, networkTopo *NetworkTopology, ageAnchor, expiresAt *metav1.Time, sched VMScheduling) error {
	for _, vm := range templateVMs {
		if err := ensureVirtualMachine(ctx, c, vm, cloneID, cloneNamespace, source, volumeStates, networkTopo, ageAnchor, expiresAt, sched); err != nil {
			return err
		}
	}
	return nil
}

// CheckVMsReady checks if all cloned VirtualMachine resources have been
// created. Clones are provisioned halted (runStrategy: Manual), so we do
// not wait for the VMIs to be running — that happens later when the user
// explicitly powers the VMs on.
func CheckVMsReady(ctx context.Context, c client.Client, templateVMs []*unstructured.Unstructured, cloneID, cloneNamespace string) ([]v1alpha1.ClonedVMStatus, bool, error) {
	allReady := true
	var statuses []v1alpha1.ClonedVMStatus

	vmGVK := schema.GroupVersionKind{
		Group: groupKubeVirt, Version: "v1", Kind: kindVirtualMachine,
	}

	for _, templateVM := range templateVMs {
		vmShortName := templateVMShortName(templateVM)
		if vmShortName == "" {
			return nil, false, fmt.Errorf("template VM %s is missing the %s label",
				templateVM.GetName(), LabelVMName)
		}
		vmName := CloneVMName(cloneID, vmShortName)
		status := v1alpha1.ClonedVMStatus{
			Name:      vmName,
			ShortName: vmShortName,
			Invisible: templateVM.GetAnnotations()[v1alpha1.AnnotationInvisible] == annotationTrue,
		}

		vm := &unstructured.Unstructured{}
		vm.SetGroupVersionKind(vmGVK)
		err := c.Get(ctx, types.NamespacedName{Name: vmName, Namespace: cloneNamespace}, vm)
		if err != nil {
			if errors.IsNotFound(err) {
				status.Message = "VM not yet created"
				allReady = false
			} else {
				return nil, false, fmt.Errorf("checking VM %s: %w", vmName, err)
			}
		} else {
			status.Ready = true
			status.Message = "halted; power on to start"
		}

		statuses = append(statuses, status)
	}

	return statuses, allReady, nil
}

// cloneVMDNSServers picks the DNS server list for a clone VM's dnsConfig,
// mirroring the policy used by the OVN subnet's dhcpV4Options so the two
// agree byte-for-byte. Mirrors buildVMDNSServers on the build side.
func cloneVMDNSServers(topo *NetworkTopology, vmShortName string) []string {
	fallback := []string{"8.8.8.8"}
	if topo == nil {
		return fallback
	}
	nics := topo.VMNICs[vmShortName]
	if len(nics) == 0 {
		return fallback
	}
	// Pick the first NIC's subnet for the DNS source.
	var sub *TopologySubnet
	for _, nic := range nics {
		for i := range topo.Subnets {
			s := &topo.Subnets[i]
			if s.Name != nic.Subnet {
				continue
			}
			sub = s
			break
		}
		if sub != nil {
			break
		}
	}
	if sub == nil {
		return fallback
	}
	internet := false
	for _, vpc := range topo.VPCs {
		if vpc.Name == sub.VPC && vpc.Internet {
			internet = true
			break
		}
	}
	servers := network.SubnetDNSServers(sub.CIDR, sub.DNS, internet)
	if len(servers) == 0 {
		return fallback
	}
	return servers
}

// stringsToAny converts a []string into a []any for unstructured fields.
func stringsToAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

func hookSidecarsJSON(pvcName string) (string, error) {
	img := os.Getenv("OPERATOR_IMAGE")
	if img == "" {
		img = "ghcr.io/ruddervirt/aileron:latest"
	}
	if idx := strings.LastIndex(img, ":"); idx > 0 {
		img = img[:idx] + "/sidecar" + img[idx:]
	} else {
		img += "/sidecar"
	}

	hooks := []map[string]any{{
		"args":  []string{"--version", "v1alpha2"},
		"image": img,
		fieldPVC: map[string]any{
			fieldName:           pvcName,
			"volumePath":        efiVarsVolumePath,
			"sharedComputePath": efiVarsSharedPath,
		},
	}}
	data, err := json.Marshal(hooks)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
