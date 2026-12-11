// SPDX-License-Identifier: GPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
	"github.com/ruddervirt/aileron/internal/clone"
	"github.com/ruddervirt/aileron/internal/namespace"
	"github.com/ruddervirt/aileron/internal/network"
)

// clonePhaseTransitions counts VirtualMachineClone phase transitions, labeled by
// the phase transitioned to.
var clonePhaseTransitions = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "aileron_clone_phase_transitions_total",
	Help: "Total VirtualMachineClone phase transitions, labeled by the phase transitioned to.",
}, []string{metricLabelPhase})

func init() {
	crmetrics.Registry.MustRegister(clonePhaseTransitions)
}

const cloneFinalizerName = "ruddervirt.io/clone-finalizer"

// cloneOwnerKind is the VirtualMachineNamespace ownerRef kind for clones.
const cloneOwnerKind = "VirtualMachineClone"

// defaultCloneTTL is the built-in fallback TTL used when neither
// spec.ttl nor DefaultCloneTTL is set. Matches the watchdog's historical
// default max VM age (30d) so behavior is unchanged on day one of this
// migration.
const defaultCloneTTL = 720 * time.Hour

// DefaultCloneMaxConcurrentProvisioning is the volume provisioning concurrency
// cap used when CLONE_MAX_CONCURRENT_PROVISIONING is unset.
const DefaultCloneMaxConcurrentProvisioning = 10

// +kubebuilder:rbac:groups=ruddervirt.io,resources=virtualmachineclones,verbs=get;list;watch;create;update;patch;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=ruddervirt.io,resources=virtualmachineclones/status,verbs=get;update;patch,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=ruddervirt.io,resources=virtualmachineclones/finalizers,verbs=update,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotcontents;volumesnapshotclasses,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch;create;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups="",resources=events,verbs=get;list;watch,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachines,verbs=get;list;watch;create;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachineinstances,verbs=get;list;watch,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=kubeovn.io,resources=vpcs;subnets,verbs=get;list;watch;create;delete;update;patch
// +kubebuilder:rbac:groups=kubeovn.io,resources=vpc-egress-gateways,verbs=get;list;watch;create;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=k8s.cni.cncf.io,resources=network-attachment-definitions,verbs=get;list;watch;create;delete,namespace=ruddervirt-system

// VirtualMachineCloneReconciler reconciles VirtualMachineClone objects.
type VirtualMachineCloneReconciler struct {
	Client     client.Client
	Scheme     *runtime.Scheme
	RESTConfig *rest.Config
	// APIReader is an uncached reader used where a stale cache read is unsafe (the
	// owning VirtualMachineNamespace lookup before clone PVCs are created). Nil falls
	// back to Client.
	APIReader client.Reader

	// DefaultCloneTTL is the fallback TTL applied when a clone doesn't set
	// spec.ttl. Zero means "use the built-in defaultCloneTTL" (mirrors
	// PVCReaper.Interval's zero-means-default convention).
	DefaultCloneTTL time.Duration

	// MaxConcurrentProvisioning caps how many clones may be in the
	// VolumeProvisioning phase at once. Clones beyond the cap wait in the Queued
	// phase, in FIFO order, so a burst waits inside aileron instead of in the CSI
	// provisioner's queue. Zero means unlimited (no Queued phase).
	MaxConcurrentProvisioning int

	// PVCTimeouts bounds Pending clone PVCs. Zero fields use the defaults.
	PVCTimeouts clone.PVCTimeouts

	// VMScheduling sets clone VMs' pod requests (clone overcommit ratios) and
	// priority class. The zero value reserves the declared resources.
	VMScheduling clone.VMScheduling

	// admitMu serializes the queue admission decision (count slots -> decide ->
	// status write).
	admitMu sync.Mutex

	snapshotManager clone.SnapshotManager
	volumeManager   clone.VolumeManager
}

func (r *VirtualMachineCloneReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	vmClone := &v1alpha1.VirtualMachineClone{}
	if err := r.Client.Get(ctx, req.NamespacedName, vmClone); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Handle deletion.
	if !vmClone.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, vmClone)
	}

	// Ensure finalizer — use Patch to avoid resourceVersion conflicts.
	if !controllerutil.ContainsFinalizer(vmClone, cloneFinalizerName) {
		finalizerPatch := client.RawPatch(types.MergePatchType,
			[]byte(`{"metadata":{"finalizers":["`+cloneFinalizerName+`"]}}`))
		if err := r.Client.Patch(ctx, vmClone, finalizerPatch); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: requeueSoon}, nil
	}

	// Initialize phase.
	if vmClone.Status.Phase == "" {
		vmClone.Status.Phase = v1alpha1.ClonePhasePending
		clonePhaseTransitions.WithLabelValues(string(v1alpha1.ClonePhasePending)).Inc()
		now := metav1.Now()
		vmClone.Status.StartTime = &now
	}

	// Check timeout. Time spent Queued for a volume provisioning slot does not
	// count: a clone that waits its turn during a burst is not stuck.
	if phase := vmClone.Status.Phase; phase != v1alpha1.ClonePhaseReady && phase != v1alpha1.ClonePhaseFailed && phase != v1alpha1.ClonePhaseQueued {
		timeout := 15 * time.Minute
		if vmClone.Spec.Timeout != nil {
			timeout = vmClone.Spec.Timeout.Duration
		}
		if vmClone.Status.StartTime != nil {
			elapsed := time.Since(vmClone.Status.StartTime.Time)
			if vmClone.Status.QueueWait != nil {
				elapsed -= vmClone.Status.QueueWait.Duration
			}
			if elapsed > timeout {
				return r.failClone(ctx, vmClone, fmt.Errorf("clone timed out after %s%s", timeout, pendingVolumesSuffix(vmClone)))
			}
		}
	}

	var result ctrl.Result
	var err error

	switch vmClone.Status.Phase {
	case v1alpha1.ClonePhasePending:
		result, err = r.handlePending(ctx, vmClone)
	case v1alpha1.ClonePhaseValidating:
		result, err = r.handleValidating(ctx, vmClone)
	case v1alpha1.ClonePhaseSnapshotSelection:
		result, err = r.handleSnapshotSelection(ctx, vmClone)
	case v1alpha1.ClonePhaseQueued:
		result, err = r.handleQueued(ctx, vmClone)
	case v1alpha1.ClonePhaseVolumeProvisioning:
		result, err = r.handleVolumeProvisioning(ctx, vmClone)
	case v1alpha1.ClonePhaseNetworking:
		result, err = r.handleNetworking(ctx, vmClone)
	case v1alpha1.ClonePhaseVMProvisioning:
		result, err = r.handleVMProvisioning(ctx, vmClone)
	case v1alpha1.ClonePhaseReady:
		return r.handlePowerManagement(ctx, vmClone)
	case v1alpha1.ClonePhaseFailed:
		return ctrl.Result{}, nil
	default:
		return r.failClone(ctx, vmClone, fmt.Errorf("unknown phase %q", vmClone.Status.Phase))
	}

	if err != nil {
		logger.Error(err, "Error reconciling clone", "phase", vmClone.Status.Phase)
	}
	return result, err
}

func (r *VirtualMachineCloneReconciler) handlePending(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) (ctrl.Result, error) {
	// Pick the clone ID: a previously recorded one, then the caller's requested
	// one, then a generated one. It is written to status only after the
	// VirtualMachineNamespace ownership check below: cleanup deletes by
	// status.cloneID, so recording an ID owned by another clone would let this
	// clone's deletion tear down the other clone's resources.
	cloneID := vmClone.Status.CloneID
	if cloneID == "" {
		cloneID = vmClone.Spec.CloneID
	}
	if cloneID == "" {
		cloneID = namespace.GenerateNamespaceName("ns-")
	}

	vmns := cloneVMNSWithID(vmClone, cloneID)
	if err := r.Client.Create(ctx, vmns); err != nil {
		if !errors.IsAlreadyExists(err) {
			return ctrl.Result{}, fmt.Errorf("creating VirtualMachineNamespace: %w", err)
		}
		existing := &v1alpha1.VirtualMachineNamespace{}
		if err := r.reader().Get(ctx, types.NamespacedName{Name: cloneID, Namespace: OperatorNamespace()}, existing); err != nil {
			// NotFound here means the record vanished between the create and the
			// read: retry the create on the next pass.
			return ctrl.Result{}, fmt.Errorf("reading existing VirtualMachineNamespace %s: %w", cloneID, err)
		}
		if !vmnsOwnedBy(existing, vmClone) {
			return r.failClone(ctx, vmClone, fmt.Errorf("VirtualMachineNamespace %s is owned by another resource", cloneID))
		}
	}

	vmClone.Status.CloneID = cloneID
	vmClone.Status.CloneNamespace = OperatorNamespace()

	if vmClone.Status.AgeAnchor == nil {
		r.resolveAgeAnchor(ctx, vmClone)
	}
	if vmClone.Status.ExpiresAt == nil {
		r.resolveExpiry(ctx, vmClone)
	}

	vmClone.Status.Phase = v1alpha1.ClonePhaseValidating
	clonePhaseTransitions.WithLabelValues(string(v1alpha1.ClonePhaseValidating)).Inc()
	vmClone.Status.Message = "validating template"
	if err := r.Client.Status().Update(ctx, vmClone); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueSoon}, nil
}

// reader returns the uncached API reader, falling back to the cached client.
func (r *VirtualMachineCloneReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// vmnsOwnedBy reports whether the VirtualMachineNamespace's ownerRef names vmClone.
func vmnsOwnedBy(vmns *v1alpha1.VirtualMachineNamespace, vmClone *v1alpha1.VirtualMachineClone) bool {
	ref := vmns.Spec.OwnerRef
	return ref != nil && ref.Kind == cloneOwnerKind &&
		ref.Name == vmClone.Name && ref.Namespace == vmClone.Namespace
}

// cloneVMNS builds the per-clone VirtualMachineNamespace bookkeeping record. It owns
// the clone's PVCs (see EnsureClonePVC), so the reaper and GC key off it.
func cloneVMNS(vmClone *v1alpha1.VirtualMachineClone) *v1alpha1.VirtualMachineNamespace {
	return cloneVMNSWithID(vmClone, vmClone.Status.CloneID)
}

func cloneVMNSWithID(vmClone *v1alpha1.VirtualMachineClone, cloneID string) *v1alpha1.VirtualMachineNamespace {
	vmns := &v1alpha1.VirtualMachineNamespace{}
	vmns.Name = cloneID
	vmns.Namespace = OperatorNamespace()
	vmns.Spec = v1alpha1.VirtualMachineNamespaceSpec{
		OwnerRef: &v1alpha1.VirtualMachineNamespaceOwnerRef{
			Kind:      cloneOwnerKind,
			Name:      vmClone.Name,
			Namespace: vmClone.Namespace,
		},
	}
	vmns.Labels = map[string]string{
		cloneLabel: cloneID,
	}
	return vmns
}

func (r *VirtualMachineCloneReconciler) handleValidating(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) (ctrl.Result, error) {
	templateNS, templateVMs, err := clone.ValidateTemplate(ctx, r.Client, vmClone.Namespace, vmClone.Spec.TemplateName)
	if err != nil {
		return r.failClone(ctx, vmClone, err)
	}

	vmClone.Status.TemplateNamespace = templateNS
	meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.CloneConditionTemplateValidated,
		Status:  metav1.ConditionTrue,
		Reason:  "Validated",
		Message: fmt.Sprintf("template namespace %s has %d VMs", templateNS, len(templateVMs)),
	})

	vmClone.Status.Phase = v1alpha1.ClonePhaseSnapshotSelection
	clonePhaseTransitions.WithLabelValues(string(v1alpha1.ClonePhaseSnapshotSelection)).Inc()
	vmClone.Status.Message = fmt.Sprintf("validated template with %d VMs", len(templateVMs))
	if err := r.Client.Status().Update(ctx, vmClone); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueSoon}, nil
}

func (r *VirtualMachineCloneReconciler) handleSnapshotSelection(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) (ctrl.Result, error) {
	templateNS := vmClone.Status.TemplateNamespace
	cloneID := vmClone.Status.CloneID

	// Build initial volume states if not yet done.
	if len(vmClone.Status.VolumeStates) == 0 {
		templateVMs, err := clone.ListTemplateVMs(ctx, r.Client, templateNS, vmClone.Spec.TemplateName)
		if err != nil {
			return ctrl.Result{}, err
		}
		states, err := r.snapshotManager.BuildInitialVolumeStates(ctx, templateVMs, templateNS)
		if err != nil {
			return ctrl.Result{}, err
		}
		vmClone.Status.VolumeStates = states
		if len(states) == 0 {
			vmClone.Status.Phase = v1alpha1.ClonePhaseNetworking
			clonePhaseTransitions.WithLabelValues(string(v1alpha1.ClonePhaseNetworking)).Inc()
			vmClone.Status.Message = "no volumes require cloning"
			if err := r.Client.Status().Update(ctx, vmClone); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: requeueSoon}, nil
		}
	}

	// Ensure snapshots for all volumes.
	allReady := true
	for i := range vmClone.Status.VolumeStates {
		state := &vmClone.Status.VolumeStates[i]
		ready, err := r.snapshotManager.EnsureBaseSnapshotReady(ctx, cloneID, state, templateNS)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("snapshot for volume %s: %w", state.VolumeName, err)
		}
		if !ready {
			allReady = false
		}
	}

	if !allReady {
		vmClone.Status.Message = "waiting for snapshots to become ready"
		if err := r.Client.Status().Update(ctx, vmClone); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.CloneConditionSnapshotSelected,
		Status:  metav1.ConditionTrue,
		Reason:  reasonReady,
		Message: "all snapshots ready",
	})
	if r.MaxConcurrentProvisioning > 0 {
		now := metav1.Now()
		vmClone.Status.Phase = v1alpha1.ClonePhaseQueued
		vmClone.Status.QueuedAt = &now
		vmClone.Status.Message = "queued: waiting for a volume provisioning slot"
	} else {
		vmClone.Status.Phase = v1alpha1.ClonePhaseVolumeProvisioning
		vmClone.Status.Message = "snapshots ready, provisioning volumes"
	}
	clonePhaseTransitions.WithLabelValues(string(vmClone.Status.Phase)).Inc()
	if err := r.Client.Status().Update(ctx, vmClone); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueSoon}, nil
}

// queuedRequeue is how often a Queued clone re-checks for a free slot.
const queuedRequeue = 5 * time.Second

// handleQueued admits the clone to VolumeProvisioning when a slot is free and it
// is at the head of the FIFO queue. Otherwise it stays Queued with a message that
// gives its position, so it does not look stuck.
func (r *VirtualMachineCloneReconciler) handleQueued(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) (ctrl.Result, error) {
	limit := r.MaxConcurrentProvisioning

	r.admitMu.Lock()
	defer r.admitMu.Unlock()

	if limit > 0 {
		position, inUse, err := r.queuePosition(ctx, vmClone, limit)
		if err != nil {
			return ctrl.Result{}, err
		}
		if position > 0 {
			msg := fmt.Sprintf("queued: waiting for a volume provisioning slot (position %d, %d of %d slots in use)", position, inUse, limit)
			if vmClone.Status.Message != msg {
				vmClone.Status.Message = msg
				if err := r.Client.Status().Update(ctx, vmClone); err != nil {
					return ctrl.Result{}, err
				}
			}
			return ctrl.Result{RequeueAfter: queuedRequeue}, nil
		}
	}

	now := metav1.Now()
	if vmClone.Status.QueuedAt != nil {
		vmClone.Status.QueueWait = &metav1.Duration{Duration: now.Sub(vmClone.Status.QueuedAt.Time).Round(time.Second)}
	}
	vmClone.Status.Phase = v1alpha1.ClonePhaseVolumeProvisioning
	vmClone.Status.Message = "snapshots ready, provisioning volumes"
	if err := r.Client.Status().Update(ctx, vmClone); err != nil {
		return ctrl.Result{}, err
	}
	clonePhaseTransitions.WithLabelValues(string(v1alpha1.ClonePhaseVolumeProvisioning)).Inc()
	return ctrl.Result{RequeueAfter: requeueSoon}, nil
}

// queuePosition counts the clones that hold a volume provisioning slot and ranks
// the Queued clones by (queuedAt, namespace, name). It returns 0 when vmClone may
// be admitted now, else its 1-based position among the clones that must wait.
// The caller must hold r.admitMu.
//
// A cache that has not yet seen a recent admission is safe: admission is strict
// FIFO, so the admitted clone still sorts ahead of every clone that is waiting,
// and it uses up a free slot whether the cache shows it Queued or provisioning.
func (r *VirtualMachineCloneReconciler) queuePosition(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone, limit int) (position, inUse int, err error) {
	list := &v1alpha1.VirtualMachineCloneList{}
	if err := r.Client.List(ctx, list); err != nil {
		return 0, 0, fmt.Errorf("listing clones for queue admission: %w", err)
	}
	self := client.ObjectKeyFromObject(vmClone)

	type entry struct {
		at  time.Time
		key types.NamespacedName
	}
	queueTime := func(c *v1alpha1.VirtualMachineClone) time.Time {
		if c.Status.QueuedAt != nil {
			return c.Status.QueuedAt.Time
		}
		return c.CreationTimestamp.Time
	}
	waiting := []entry{{at: queueTime(vmClone), key: self}}
	for i := range list.Items {
		c := &list.Items[i]
		key := client.ObjectKeyFromObject(c)
		if key == self || !c.DeletionTimestamp.IsZero() {
			continue
		}
		switch c.Status.Phase {
		case v1alpha1.ClonePhaseVolumeProvisioning:
			inUse++
		case v1alpha1.ClonePhaseQueued:
			waiting = append(waiting, entry{at: queueTime(c), key: key})
		}
	}

	sort.Slice(waiting, func(a, b int) bool {
		if !waiting[a].at.Equal(waiting[b].at) {
			return waiting[a].at.Before(waiting[b].at)
		}
		if waiting[a].key.Namespace != waiting[b].key.Namespace {
			return waiting[a].key.Namespace < waiting[b].key.Namespace
		}
		return waiting[a].key.Name < waiting[b].key.Name
	})
	free := max(0, limit-inUse)
	for rank, w := range waiting {
		if w.key != self {
			continue
		}
		if rank < free {
			return 0, inUse, nil
		}
		return rank - free + 1, inUse, nil
	}
	return 0, inUse, nil // unreachable: self is always in waiting
}

// pendingVolumesSuffix names the volumes and PVCs that are not yet bound, so a
// timeout during volume provisioning says which storage it waited for.
func pendingVolumesSuffix(vmClone *v1alpha1.VirtualMachineClone) string {
	if vmClone.Status.Phase != v1alpha1.ClonePhaseVolumeProvisioning {
		return ""
	}
	var pending []string
	for _, st := range vmClone.Status.VolumeStates {
		if st.Phase == v1alpha1.CloneVolumePhasePVCBound || st.Phase == v1alpha1.CloneVolumePhaseComplete {
			continue
		}
		p := "volume " + st.VolumeName
		if st.PersistentVolumeClaimName != "" {
			p += " (PVC " + st.PersistentVolumeClaimName + ")"
		}
		if st.Message != "" {
			p += ": " + st.Message
		}
		pending = append(pending, p)
	}
	if len(pending) == 0 {
		return ""
	}
	return "; still Pending: " + strings.Join(pending, ", ")
}

func (r *VirtualMachineCloneReconciler) handleVolumeProvisioning(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) (ctrl.Result, error) {
	cloneNS := vmClone.Status.CloneNamespace
	cloneID := vmClone.Status.CloneID

	// The per-clone VirtualMachineNamespace CR owns the clone PVCs so they are
	// garbage-collected with the clone. It is read uncached: a cache that still holds
	// a just-deleted record would hand back a dead UID, and GC immediately deletes any
	// PVC owned by a UID that no longer exists. If the record is missing (deleted out
	// from under an in-progress clone), recreate it and requeue rather than create
	// unowned PVCs — the next pass picks up the new record's UID.
	owner := &v1alpha1.VirtualMachineNamespace{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: cloneID, Namespace: OperatorNamespace()}, owner); err != nil {
		if !errors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("getting owning VirtualMachineNamespace %s: %w", cloneID, err)
		}
		log.FromContext(ctx).Info("Owning VirtualMachineNamespace missing for in-progress clone; recreating", "vmns", cloneID)
		if err := r.Client.Create(ctx, cloneVMNS(vmClone)); err != nil && !errors.IsAlreadyExists(err) {
			return ctrl.Result{}, fmt.Errorf("recreating VirtualMachineNamespace %s: %w", cloneID, err)
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	allReady := true
	for i := range vmClone.Status.VolumeStates {
		state := &vmClone.Status.VolumeStates[i]

		if state.Phase == v1alpha1.CloneVolumePhaseComplete || state.Phase == v1alpha1.CloneVolumePhasePVCBound {
			continue
		}

		ready, err := r.volumeManager.EnsureClonePVC(ctx, cloneID, state, cloneNS, owner, vmClone.Status.ExpiresAt)
		if err != nil {
			// A dead/terminating snapshot or a PVC that cannot provision is terminal:
			// fail the clone fast with a clear condition instead of retrying forever.
			if clone.IsSnapshotUnusable(err) {
				meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
					Type:    v1alpha1.CloneConditionVolumesReady,
					Status:  metav1.ConditionFalse,
					Reason:  "SnapshotUnusable",
					Message: fmt.Sprintf("volume %s: %v", state.VolumeName, err),
				})
				return r.failClone(ctx, vmClone, fmt.Errorf("volume %s: %w", state.VolumeName, err))
			}
			return ctrl.Result{}, fmt.Errorf("clone PVC for %s: %w", state.VolumeName, err)
		}
		if !ready {
			allReady = false
		}
	}

	if !allReady {
		vmClone.Status.Message = "provisioning volumes"
		if err := r.Client.Status().Update(ctx, vmClone); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.CloneConditionVolumesReady,
		Status:  metav1.ConditionTrue,
		Reason:  reasonReady,
		Message: "all volumes provisioned",
	})
	vmClone.Status.Phase = v1alpha1.ClonePhaseNetworking
	clonePhaseTransitions.WithLabelValues(string(v1alpha1.ClonePhaseNetworking)).Inc()
	vmClone.Status.Message = "volumes ready, configuring network"
	if err := r.Client.Status().Update(ctx, vmClone); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueSoon}, nil
}

//nolint:gocyclo
func (r *VirtualMachineCloneReconciler) handleNetworking(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	cloneNS := vmClone.Status.CloneNamespace

	// Derive network topology: explicit spec takes priority, then template annotation.
	var vpcs []v1alpha1.VPC
	var subnets []v1alpha1.Subnet

	if vmClone.Spec.Network != nil {
		vpcs = vmClone.Spec.Network.VPCs
		subnets = vmClone.Spec.Network.Subnets
	} else {
		// Auto-derive from template VM annotations.
		topo, err := r.extractTopoFromTemplate(ctx, vmClone)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("extracting network topology: %w", err)
		}
		if topo == nil {
			vmClone.Status.Phase = v1alpha1.ClonePhaseVMProvisioning
			clonePhaseTransitions.WithLabelValues(string(v1alpha1.ClonePhaseVMProvisioning)).Inc()
			vmClone.Status.Message = "no network topology, provisioning VMs"
			if err := r.Client.Status().Update(ctx, vmClone); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: requeueSoon}, nil
		}
		for _, v := range topo.VPCs {
			vpcs = append(vpcs, v1alpha1.VPC{Name: v.Name, Internet: v.Internet})
		}
		for _, s := range topo.Subnets {
			subnets = append(subnets, v1alpha1.Subnet{
				Name:      s.Name,
				VPC:       s.VPC,
				CIDR:      s.CIDR,
				DHCP:      s.DHCP,
				DNS:       s.DNS,
				Unmanaged: s.Unmanaged,
			})
		}
		if vmClone.Status.Network == nil {
			logger.Info("Derived network topology from template", "vpcs", len(vpcs), "subnets", len(subnets))
		}
	}

	if len(vpcs) == 0 && len(subnets) == 0 {
		vmClone.Status.Phase = v1alpha1.ClonePhaseVMProvisioning
		clonePhaseTransitions.WithLabelValues(string(v1alpha1.ClonePhaseVMProvisioning)).Inc()
		vmClone.Status.Message = "no network configuration, provisioning VMs"
		if err := r.Client.Status().Update(ctx, vmClone); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: requeueSoon}, nil
	}

	cloneID := vmClone.Status.CloneID
	labels := map[string]string{
		cloneLabel: cloneID,
	}

	// Ensure VPCs.
	var vpcsCreated []string
	for _, vpcSpec := range vpcs {
		vpcName := network.VPCName(vmClone.Status.CloneID, vpcSpec.Name)
		if err := network.EnsureVPC(ctx, r.Client, vpcName, cloneNS, labels); err != nil {
			return ctrl.Result{}, fmt.Errorf("ensuring VPC %s: %w", vpcName, err)
		}
		vpcsCreated = append(vpcsCreated, vpcName)
	}

	// Check VPC readiness before creating subnets.
	for _, vpcName := range vpcsCreated {
		ready, err := network.IsVPCReady(ctx, r.Client, vpcName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ready {
			vmClone.Status.Network = &v1alpha1.CloneNetworkStatus{
				VPCsCreated: vpcsCreated,
				Ready:       false,
			}
			vmClone.Status.Message = "waiting for VPCs to be ready"
			if err := r.Client.Status().Update(ctx, vmClone); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}

	// Ensure OVN subnets and their NADs.
	var subnetsCreated []string
	for i, subnetSpec := range subnets {
		subnetName := network.SubnetName(vmClone.Status.CloneID, subnetSpec.Name)
		vpcName := network.VPCName(vmClone.Status.CloneID, subnetSpec.VPC)
		if subnetSpec.VPC == "" && len(vpcsCreated) > 0 {
			vpcName = vpcsCreated[0]
		}
		cidr := subnetSpec.CIDR
		if cidr == "" {
			cidr = fmt.Sprintf("10.0.%d.0/24", i)
		}

		// Find if this subnet's VPC has internet.
		vpcInternet := false
		for _, v := range vpcs {
			if v.Name == subnetSpec.VPC && v.Internet {
				vpcInternet = true
				break
			}
		}

		netSubnetSpec := network.SubnetSpec{
			CIDR: cidr,
			DHCP: subnetSpec.DHCP == nil || *subnetSpec.DHCP,
			DNS:  subnetSpec.DNS,
		}
		// Mirror the build-side unmanaged translation (see internal/build/network.go
		// and SubnetSpec.ApplyUnmanaged): OVN DHCP off, gateway probe skipped, OVN
		// gateway router port relocated off the guest gateway's address.
		if subnetSpec.Unmanaged {
			if err := netSubnetSpec.ApplyUnmanaged(); err != nil {
				return r.failClone(ctx, vmClone, fmt.Errorf("subnet %q: %w", subnetSpec.Name, err))
			}
		}

		if err := network.EnsureSubnet(ctx, r.Client, subnetName, vpcName, cloneNS, netSubnetSpec, vpcInternet, labels); err != nil {
			return ctrl.Result{}, fmt.Errorf("ensuring subnet %s: %w", subnetName, err)
		}
		subnetsCreated = append(subnetsCreated, subnetName)
	}

	// Check OVN subnet readiness.
	allReady := true
	for _, subnetName := range subnetsCreated {
		ready, err := network.IsSubnetReady(ctx, r.Client, subnetName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ready {
			allReady = false
		}
	}

	// Ensure egress gateways for internet-enabled VPCs.
	var egressCreated []string
	if allReady {
		for _, vpcSpec := range vpcs {
			if !vpcSpec.Internet {
				continue
			}
			vpcName := network.VPCName(vmClone.Status.CloneID, vpcSpec.Name)
			gwName := vpcName + "-egress"

			// Skip unmanaged subnets: their entire usable range is excluded
			// from OVN IPAM, so the egress gateway pod can't get an IP.
			var vpcSubnetNames []string
			var firstSubnet string
			for _, s := range subnets {
				if s.VPC != vpcSpec.Name || s.Unmanaged {
					continue
				}
				sn := network.SubnetName(vmClone.Status.CloneID, s.Name)
				vpcSubnetNames = append(vpcSubnetNames, sn)
				if firstSubnet == "" {
					firstSubnet = sn
				}
			}
			if len(vpcSubnetNames) == 0 {
				logger.Info("VPC has internet=true but no managed subnets for egress gateway; skipping", "vpc", vpcSpec.Name)
				continue
			}

			if err := network.EnsureEgressGateway(ctx, r.Client, gwName, cloneNS, vpcName, firstSubnet, vpcSubnetNames, labels); err != nil {
				return ctrl.Result{}, fmt.Errorf("ensuring egress gateway for VPC %s: %w", vpcSpec.Name, err)
			}
			egressCreated = append(egressCreated, gwName)

			ready, internalIP, err := network.IsEgressGatewayReady(ctx, r.Client, gwName, cloneNS)
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("checking egress gateway readiness: %w", err)
			}
			if !ready {
				allReady = false
			} else if internalIP != "" {
				if err := network.EnsureVPCDefaultRoute(ctx, r.Client, vpcName, internalIP); err != nil {
					return ctrl.Result{}, fmt.Errorf("setting VPC default route: %w", err)
				}
			}
		}
	}

	vmClone.Status.Network = &v1alpha1.CloneNetworkStatus{
		VPCsCreated:           vpcsCreated,
		SubnetsCreated:        subnetsCreated,
		EgressGatewaysCreated: egressCreated,
		Ready:                 allReady,
	}

	if !allReady {
		vmClone.Status.Message = "waiting for network resources to be ready"
		if err := r.Client.Status().Update(ctx, vmClone); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// Register subnet CIDRs in the ovn40subnets ipset for DHCP to work.
	if r.RESTConfig != nil {
		for i, s := range subnets {
			cidr := s.CIDR
			if cidr == "" {
				cidr = fmt.Sprintf("10.0.%d.0/24", i)
			}
			if err := network.EnsureIPSetEntry(ctx, r.Client, r.RESTConfig, cidr); err != nil {
				logger.Error(err, "Failed to add subnet CIDR to ovn40subnets ipset", "cidr", cidr)
			}
		}
	}

	meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.CloneConditionNetworkReady,
		Status:  metav1.ConditionTrue,
		Reason:  reasonReady,
		Message: "network resources ready",
	})
	vmClone.Status.Phase = v1alpha1.ClonePhaseVMProvisioning
	clonePhaseTransitions.WithLabelValues(string(v1alpha1.ClonePhaseVMProvisioning)).Inc()
	vmClone.Status.Message = "network ready, creating VMs"
	if err := r.Client.Status().Update(ctx, vmClone); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueSoon}, nil
}

// extractTopoFromTemplate reads the network topology annotation from the first
// template VM that has one.
func (r *VirtualMachineCloneReconciler) extractTopoFromTemplate(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) (*clone.NetworkTopology, error) {
	templateVMs, err := clone.ListTemplateVMs(ctx, r.Client, vmClone.Status.TemplateNamespace, vmClone.Spec.TemplateName)
	if err != nil {
		return nil, err
	}
	for _, vm := range templateVMs {
		topo, err := clone.ExtractNetworkTopology(vm)
		if err != nil {
			return nil, err
		}
		if topo != nil {
			return topo, nil
		}
	}
	return nil, nil
}

func (r *VirtualMachineCloneReconciler) handleVMProvisioning(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) (ctrl.Result, error) {
	templateNS := vmClone.Status.TemplateNamespace
	cloneNS := vmClone.Status.CloneNamespace

	templateVMs, err := clone.ListTemplateVMs(ctx, r.Client, templateNS, vmClone.Spec.TemplateName)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Extract network topology from template for network rewiring.
	var networkTopo *clone.NetworkTopology
	for _, vm := range templateVMs {
		topo, err := clone.ExtractNetworkTopology(vm)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("extracting network topology: %w", err)
		}
		if topo != nil {
			networkTopo = topo
			break
		}
	}

	// Create VMs.
	source := vmClone.GetAnnotations()[v1alpha1.AnnotationOrigin]
	if err := clone.EnsureVMs(ctx, r.Client, templateVMs, vmClone.Status.CloneID, cloneNS, source, vmClone.Status.VolumeStates, networkTopo, vmClone.Status.AgeAnchor, vmClone.Status.ExpiresAt, r.VMScheduling); err != nil {
		return ctrl.Result{}, fmt.Errorf("creating VMs: %w", err)
	}

	// Check VM readiness.
	statuses, allReady, err := clone.CheckVMsReady(ctx, r.Client, templateVMs, vmClone.Status.CloneID, cloneNS)
	if err != nil {
		return ctrl.Result{}, err
	}
	vmClone.Status.VMStatuses = statuses

	if !allReady {
		vmClone.Status.Message = "waiting for VMs to become ready"
		if err := r.Client.Status().Update(ctx, vmClone); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	// All ready.
	now := metav1.Now()
	vmClone.Status.CompletionTime = &now
	vmClone.Status.Phase = v1alpha1.ClonePhaseReady
	clonePhaseTransitions.WithLabelValues(string(v1alpha1.ClonePhaseReady)).Inc()
	vmClone.Status.Message = "clone complete"
	vmClone.Status.EgressGatewayReady = true

	meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.CloneConditionVMProvisioned,
		Status:  metav1.ConditionTrue,
		Reason:  reasonReady,
		Message: "all VMs provisioned",
	})
	meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.CloneConditionReady,
		Status:  metav1.ConditionTrue,
		Reason:  reasonReady,
		Message: "clone complete",
	})

	if err := r.Client.Status().Update(ctx, vmClone); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *VirtualMachineCloneReconciler) handlePowerManagement(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	cloneID := vmClone.Status.CloneID
	cloneNS := vmClone.Status.CloneNamespace

	// Check if any VMIs are running for this clone.
	vmiList := &unstructured.UnstructuredList{}
	vmiList.SetGroupVersionKind(schema.GroupVersionKind{
		Group: groupKubeVirt, Version: "v1", Kind: "VirtualMachineInstanceList",
	})
	if err := r.Client.List(ctx, vmiList,
		client.InNamespace(cloneNS),
		client.MatchingLabels{cloneLabel: cloneID},
	); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing clone VMIs: %w", err)
	}
	anyVMRunning := len(vmiList.Items) > 0

	// Egress tracks VM power: up when any VM is running, down when all stopped.
	// User can override via spec.egressGateway.enabled.
	egressEnabled := anyVMRunning
	if vmClone.Spec.EgressGateway != nil && vmClone.Spec.EgressGateway.Enabled != nil {
		egressEnabled = *vmClone.Spec.EgressGateway.Enabled
	}

	changed := false
	scaleFailed := false
	if vmClone.Status.Network != nil {
		for _, gwName := range vmClone.Status.Network.EgressGatewaysCreated {
			var replicas int64
			if egressEnabled {
				replicas = 1
			}
			if err := network.ScaleEgressGateway(ctx, r.Client, gwName, cloneNS, replicas); err != nil {
				logger.Error(err, "Failed to scale egress gateway", "gateway", gwName)
				scaleFailed = true
			}
		}
		if egressEnabled != vmClone.Status.EgressGatewayReady {
			changed = true
		}

		// Self-heal the VPC default route. The gateway pod can be replaced
		// at any time (crash, eviction, node drain) and comes back with a
		// new internal IP; EnsureVPCDefaultRoute only ran once, when the
		// clone first left the Networking phase, so a route left pointing
		// at a dead pod IP would otherwise never be corrected. Re-verify it
		// on every power-management poll instead.
		if egressEnabled && !scaleFailed {
			for _, gwName := range vmClone.Status.Network.EgressGatewaysCreated {
				vpcName := strings.TrimSuffix(gwName, "-egress")
				ready, internalIP, err := network.IsEgressGatewayReady(ctx, r.Client, gwName, cloneNS)
				if err != nil {
					logger.Error(err, "Failed to check egress gateway readiness", "gateway", gwName)
					continue
				}
				if !ready || internalIP == "" {
					continue
				}
				if err := network.EnsureVPCDefaultRoute(ctx, r.Client, vpcName, internalIP); err != nil {
					logger.Error(err, "Failed to correct VPC default route", "vpc", vpcName, "gateway", gwName)
				}
			}
		}
	}

	// Update status. Only report the new state if every gateway actually
	// scaled — otherwise EgressGatewayReady would claim a state we never reached.
	if !scaleFailed {
		vmClone.Status.EgressGatewayReady = egressEnabled
	}

	if err := r.Client.Status().Update(ctx, vmClone); err != nil {
		if errors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: requeueSoon}, nil
		}
		return ctrl.Result{}, err
	}

	if changed {
		logger.Info("Egress gateway state changed", "enabled", egressEnabled, "anyVMRunning", anyVMRunning)
	}

	// Retry soon if a gateway failed to scale so we converge instead of waiting
	// a full poll interval with the wrong replica count.
	if scaleFailed {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// Poll periodically to detect VM power changes (VMI creation/deletion).
	if changed {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

func (r *VirtualMachineCloneReconciler) handleDeletion(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(vmClone, cloneFinalizerName) {
		return ctrl.Result{}, nil
	}

	cloneNS := vmClone.Status.CloneNamespace
	cloneID := vmClone.Status.CloneID

	// Delete namespaced resources by clone label FIRST, so KubeOVN can release
	// their IPs before the subnets they sit on are torn down below.
	if cloneNS != "" {
		listOpts := []client.ListOption{
			client.InNamespace(cloneNS),
			client.MatchingLabels{cloneLabel: cloneID},
		}

		for _, gvk := range []schema.GroupVersionKind{
			{Group: groupKubeVirt, Version: "v1", Kind: kindVirtualMachineInstance},
			{Group: groupKubeVirt, Version: "v1", Kind: kindVirtualMachine},
			{Group: "", Version: "v1", Kind: kindPersistentVolumeClaim},
			{Group: "k8s.cni.cncf.io", Version: "v1", Kind: "NetworkAttachmentDefinition"},
			{Group: groupSnapshot, Version: "v1", Kind: kindVolumeSnapshot},
		} {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(gvk)
			if err := r.Client.List(ctx, list, listOpts...); err != nil {
				logger.Error(err, "Failed to list resources for cleanup", "gvk", gvk)
				continue
			}
			for i := range list.Items {
				// Never delete shared base snapshots during per-clone teardown.
				// They are reused by every clone of the same template and are
				// garbage-collected with the build instead. Deleting one here
				// strands every other clone's PVCs in Pending ("snapshot is
				// currently being deleted"). New base snapshots no longer carry a
				// clone label, but legacy ones still do and would match the list
				// above, so this guard catches them by the base-snapshot label.
				if _, isBaseSnapshot := list.Items[i].GetLabels()["ruddervirt.io/base-snapshot"]; isBaseSnapshot {
					continue
				}
				if err := r.Client.Delete(ctx, &list.Items[i]); err != nil && !errors.IsNotFound(err) {
					logger.Error(err, "Failed to delete resource", "gvk", gvk, "name", list.Items[i].GetName())
				}
			}
		}
	}

	// Delete cluster-scoped network resources (egress gateways → subnets →
	// VPCs), discovered by the clone-id label unioned with status so a lost
	// status can't orphan them. Gate finalizer removal on full teardown — see
	// TeardownNetwork. Mirrors the build controller's deletion path.
	if cloneID != "" {
		var statusVPCs, statusSubnets []string
		if vmClone.Status.Network != nil {
			statusVPCs = vmClone.Status.Network.VPCsCreated
			statusSubnets = vmClone.Status.Network.SubnetsCreated
		}
		sel := map[string]string{cloneLabel: cloneID}
		done, err := network.TeardownNetwork(ctx, r.Client, cloneID, cloneNS, sel, statusVPCs, statusSubnets)
		if err != nil {
			logger.Error(err, "Network teardown failed, requeueing")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		if !done {
			logger.Info("Network resources still present, requeueing")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		// Drop this clone's subnet CIDRs from the ovn40subnets ipset — but only
		// the ones no other build/clone still declares (clones of the same
		// template all share CIDRs, and the ipset holds one entry per CIDR).
		// Must run after TeardownNetwork reports done so this clone's own
		// subnets no longer count as users. Best-effort, like the add path.
		if r.RESTConfig != nil {
			for _, cidr := range r.cloneSubnetCIDRs(ctx, vmClone) {
				if err := network.RemoveIPSetEntryIfUnused(ctx, r.Client, r.RESTConfig, cidr); err != nil {
					logger.Error(err, "Failed to remove subnet CIDR from ovn40subnets ipset", "cidr", cidr)
				}
			}
		}
	}

	// Delete the VirtualMachineNamespace CR. When the delete arrived after the
	// record was created but before status.cloneID was written, spec.cloneID
	// names the record. It is used only for this owned-record lookup, never as a
	// selector for the cleanup above.
	vmnsName := vmClone.Status.CloneID
	if vmnsName == "" {
		vmnsName = vmClone.Spec.CloneID
	}
	if vmnsName != "" {
		if err := r.deleteOwnedVMNS(ctx, vmClone, vmnsName); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Re-fetch to get latest resourceVersion — cleanup above may have
	// triggered reconciles that updated the object.
	latest := &v1alpha1.VirtualMachineClone{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: vmClone.Name, Namespace: vmClone.Namespace}, latest); err != nil {
		return ctrl.Result{}, fmt.Errorf("re-fetching clone for finalizer removal: %w", err)
	}
	controllerutil.RemoveFinalizer(latest, cloneFinalizerName)
	if err := r.Client.Update(ctx, latest); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// deleteOwnedVMNS deletes the named VirtualMachineNamespace only if vmClone owns
// it. The UID precondition stops this pass from deleting a replacement record
// with the same name created after the read.
func (r *VirtualMachineCloneReconciler) deleteOwnedVMNS(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone, name string) error {
	vmns := &v1alpha1.VirtualMachineNamespace{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: name, Namespace: OperatorNamespace()}, vmns); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading VirtualMachineNamespace %s: %w", name, err)
	}
	if !vmnsOwnedBy(vmns, vmClone) {
		log.FromContext(ctx).Info("Not deleting VirtualMachineNamespace owned by another resource", "vmns", name)
		return nil
	}
	if err := r.Client.Delete(ctx, vmns, client.Preconditions{UID: &vmns.UID}); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("deleting VirtualMachineNamespace %s: %w", name, err)
	}
	return nil
}

// cloneSubnetCIDRs returns the CIDRs of the clone's subnets, derived the same
// way handleNetworking derives them (explicit spec first, then the template's
// topology annotation), including the same positional default for an empty
// CIDR. Used at deletion time, when the live subnets are already gone and can
// no longer be read. Best-effort: returns nil when the template has been
// deleted out from under the clone.
func (r *VirtualMachineCloneReconciler) cloneSubnetCIDRs(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) []string {
	var subnets []v1alpha1.Subnet
	if vmClone.Spec.Network != nil {
		subnets = vmClone.Spec.Network.Subnets
	} else if topo, err := r.extractTopoFromTemplate(ctx, vmClone); err == nil && topo != nil {
		for _, s := range topo.Subnets {
			subnets = append(subnets, v1alpha1.Subnet{Name: s.Name, CIDR: s.CIDR})
		}
	}
	cidrs := make([]string, 0, len(subnets))
	for i, s := range subnets {
		cidr := s.CIDR
		if cidr == "" {
			cidr = fmt.Sprintf("10.0.%d.0/24", i)
		}
		cidrs = append(cidrs, cidr)
	}
	return cidrs
}

func (r *VirtualMachineCloneReconciler) failClone(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone, reason error) (ctrl.Result, error) {
	vmClone.Status.Phase = v1alpha1.ClonePhaseFailed
	clonePhaseTransitions.WithLabelValues(string(v1alpha1.ClonePhaseFailed)).Inc()
	vmClone.Status.Message = reason.Error()
	now := metav1.Now()
	vmClone.Status.CompletionTime = &now

	meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.CloneConditionReady,
		Status:  metav1.ConditionFalse,
		Reason:  statusFailed,
		Message: reason.Error(),
	})

	if err := r.Client.Status().Update(ctx, vmClone); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// resolveAgeAnchor resolves Status.AgeAnchor from the spec's replacesCloneID
// (looked up in the cluster) or spec.ageAnchor as a fallback. Sets the
// AgeAnchorResolved condition to record the outcome.
func (r *VirtualMachineCloneReconciler) resolveAgeAnchor(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) {
	logger := log.FromContext(ctx)

	if vmClone.Spec.ReplacesCloneID == "" && vmClone.Spec.AgeAnchor == nil {
		return
	}

	if vmClone.Spec.ReplacesCloneID != "" {
		cloneList := &v1alpha1.VirtualMachineCloneList{}
		if err := r.Client.List(ctx, cloneList); err != nil {
			logger.Error(err, "Listing VirtualMachineClones for replacesCloneID lookup", "replacesCloneID", vmClone.Spec.ReplacesCloneID)
		} else {
			for i := range cloneList.Items {
				prev := &cloneList.Items[i]
				if prev.UID == vmClone.UID {
					continue
				}
				if prev.Status.CloneID != vmClone.Spec.ReplacesCloneID {
					continue
				}
				anchor := prev.Status.AgeAnchor
				if anchor == nil {
					t := prev.CreationTimestamp
					anchor = &t
				}
				vmClone.Status.AgeAnchor = anchor
				meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
					Type:    v1alpha1.CloneConditionAgeAnchorResolved,
					Status:  metav1.ConditionTrue,
					Reason:  "Inherited",
					Message: fmt.Sprintf("inherited age anchor %s from clone %s (cloneID %s)", anchor.UTC().Format(time.RFC3339), prev.Name, prev.Status.CloneID),
				})
				return
			}
		}
	}

	if vmClone.Spec.AgeAnchor != nil {
		t := *vmClone.Spec.AgeAnchor
		vmClone.Status.AgeAnchor = &t
		meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
			Type:    v1alpha1.CloneConditionAgeAnchorResolved,
			Status:  metav1.ConditionTrue,
			Reason:  "Explicit",
			Message: fmt.Sprintf("using spec.ageAnchor %s", t.UTC().Format(time.RFC3339)),
		})
		return
	}

	logger.Info("predecessor clone not found, no spec.ageAnchor set; proceeding without inherited age",
		"replacesCloneID", vmClone.Spec.ReplacesCloneID)
	meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.CloneConditionAgeAnchorResolved,
		Status:  metav1.ConditionFalse,
		Reason:  "NotFound",
		Message: fmt.Sprintf("predecessor clone with cloneID %q not found and no spec.ageAnchor provided", vmClone.Spec.ReplacesCloneID),
	})
}

// resolveExpiry resolves Status.ExpiresAt, the absolute time this clone's VMs
// become eligible for watchdog deletion. When spec.replacesCloneID names a
// predecessor that already has its own status.expiresAt set, that value is
// inherited verbatim rather than recomputed — TTL is per-clone, so recomputing
// from this clone's own effective TTL could silently change the wall-clock
// time the predecessor's VMs were meant to die. Otherwise expiry is computed
// as the resolved age anchor (or, absent one, this clone's start time) plus
// the effective TTL (spec.ttl, else r.DefaultCloneTTL, else defaultCloneTTL).
func (r *VirtualMachineCloneReconciler) resolveExpiry(ctx context.Context, vmClone *v1alpha1.VirtualMachineClone) {
	logger := log.FromContext(ctx)

	if vmClone.Spec.ReplacesCloneID != "" {
		cloneList := &v1alpha1.VirtualMachineCloneList{}
		if err := r.Client.List(ctx, cloneList); err != nil {
			logger.Error(err, "Listing VirtualMachineClones for replacesCloneID expiry lookup", "replacesCloneID", vmClone.Spec.ReplacesCloneID)
		} else {
			for i := range cloneList.Items {
				prev := &cloneList.Items[i]
				if prev.UID == vmClone.UID || prev.Status.CloneID != vmClone.Spec.ReplacesCloneID {
					continue
				}
				if prev.Status.ExpiresAt != nil {
					t := *prev.Status.ExpiresAt
					vmClone.Status.ExpiresAt = &t
					meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
						Type:    v1alpha1.CloneConditionExpiryResolved,
						Status:  metav1.ConditionTrue,
						Reason:  "Inherited",
						Message: fmt.Sprintf("inherited expiresAt %s from clone %s (cloneID %s)", t.UTC().Format(time.RFC3339), prev.Name, prev.Status.CloneID),
					})
					return
				}
				break // predecessor found but has no expiresAt (pre-migration); fall through to compute.
			}
		}
	}

	ttl := defaultCloneTTL
	if r.DefaultCloneTTL > 0 {
		ttl = r.DefaultCloneTTL
	}
	if vmClone.Spec.TTL != nil && vmClone.Spec.TTL.Duration > 0 {
		ttl = vmClone.Spec.TTL.Duration
	}

	base := vmClone.Status.StartTime
	if vmClone.Status.AgeAnchor != nil {
		base = vmClone.Status.AgeAnchor
	}
	if base == nil {
		now := metav1.Now()
		base = &now
	}

	expires := metav1.NewTime(base.Add(ttl))
	vmClone.Status.ExpiresAt = &expires
	meta.SetStatusCondition(&vmClone.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.CloneConditionExpiryResolved,
		Status:  metav1.ConditionTrue,
		Reason:  "Computed",
		Message: fmt.Sprintf("expiresAt = %s (base %s + ttl %s)", expires.UTC().Format(time.RFC3339), base.UTC().Format(time.RFC3339), ttl),
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *VirtualMachineCloneReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.snapshotManager = clone.SnapshotManager{Client: r.Client}
	r.volumeManager = clone.VolumeManager{Client: r.Client, Timeouts: r.PVCTimeouts}

	// The Pending-PVC check reads the provisioner's events on each clone PVC.
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Event{},
		clone.EventInvolvedObjectNameField, clone.IndexEventByInvolvedObjectName); err != nil {
		return fmt.Errorf("indexing events by involvedObject.name: %w", err)
	}

	// Watch VMIs so the reconciler reacts immediately when VMs start/stop,
	// allowing automatic egress gateway scaling.
	vmi := &unstructured.Unstructured{}
	vmi.SetGroupVersionKind(schema.GroupVersionKind{
		Group: groupKubeVirt, Version: "v1", Kind: kindVirtualMachineInstance,
	})

	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.VirtualMachineClone{}).
		Watches(vmi, handler.EnqueueRequestsFromMapFunc(r.vmiToClone)).
		Named("virtualmachineclone").
		Complete(r)
}

// vmiToClone maps a VMI event to the owning VirtualMachineClone reconcile request.
func (r *VirtualMachineCloneReconciler) vmiToClone(ctx context.Context, obj client.Object) []ctrl.Request {
	labels := obj.GetLabels()
	cloneID := labels[cloneLabel]
	if cloneID == "" {
		return nil
	}

	// Find the clone CR that owns this cloneID.
	cloneList := &v1alpha1.VirtualMachineCloneList{}
	if err := r.Client.List(ctx, cloneList); err != nil {
		return nil
	}
	for _, c := range cloneList.Items {
		if c.Status.CloneID == cloneID {
			return []ctrl.Request{{NamespacedName: client.ObjectKeyFromObject(&c)}}
		}
	}
	return nil
}
