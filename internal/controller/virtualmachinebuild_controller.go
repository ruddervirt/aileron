// SPDX-License-Identifier: GPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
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
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
	"github.com/ruddervirt/aileron/internal/build"
	"github.com/ruddervirt/aileron/internal/clone"
	"github.com/ruddervirt/aileron/internal/namespace"
	"github.com/ruddervirt/aileron/internal/network"
)

// buildsDeletedUnclonable counts VirtualMachineBuild CRs the controller has
// deleted because their template stayed unclonable past FAILURE_RETENTION —
// the metric-side half of the audit trail deleteIfUnclonableTooLong also
// writes as a log line and a Kubernetes Event, so a mass deletion (e.g. every
// pre-existing unclonable build flipping at once on operator upgrade) is
// distinguishable from user-initiated deletes without grepping logs.
var buildsDeletedUnclonable = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "aileron_builds_deleted_unclonable_total",
	Help: "Total VirtualMachineBuild CRs deleted because their template stayed unclonable past FAILURE_RETENTION.",
})

// buildPhaseTransitions counts VirtualMachineBuild phase transitions, labeled by
// the phase transitioned to.
var buildPhaseTransitions = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "aileron_build_phase_transitions_total",
	Help: "Total VirtualMachineBuild phase transitions, labeled by the phase transitioned to.",
}, []string{metricLabelPhase})

func init() {
	crmetrics.Registry.MustRegister(buildsDeletedUnclonable, buildPhaseTransitions)
}

const (
	requeueInterval = 15 * time.Second
	finalizerName   = "ruddervirt.io/cleanup"

	// requeueSoon re-runs a reconcile shortly after it advanced a phase or
	// lost a write conflict. The write itself usually triggers a reconcile
	// through the watch, so this delay is only a safety net. It replaces the
	// deprecated Result.Requeue (controller-runtime v0.25).
	requeueSoon = 1 * time.Second

	// disksNormalizedAnnotation marks that disk normalization (inheriting the
	// boot disk for buildRef sources) has already run, so it is not applied
	// twice across the requeues of the initial-setup phase.
	disksNormalizedAnnotation = "ruddervirt.io/disks-normalized"

	// ServiceAccountName is the service account used by the controller.
	ServiceAccountName = "aileron-controller-manager"

	// cdiImporterAppLabel is the value of the "app" label CDI stamps on its
	// importer worker pods (including the populator "prime" importer,
	// importer-prime-<target-pvc-uid>). These pods are created by CDI, not
	// aileron, so they do not carry our build-id label.
	cdiImporterAppLabel = "containerized-data-importer"

	// cdiImportPVCNameAnnotation on a CDI importer pod names the PVC it is
	// importing into. For the legacy (non-populator) importer this is the
	// build's target PVC; for the populator importer it is the prime PVC.
	cdiImportPVCNameAnnotation = "cdi.kubevirt.io/storage.import.importPvcName"
)

// OperatorNamespace returns the namespace where the controller runs.
// Set via OPERATOR_NAMESPACE env var (injected by Helm from .Release.Namespace).
func OperatorNamespace() string {
	if ns := os.Getenv("OPERATOR_NAMESPACE"); ns != "" {
		return ns
	}
	return "ruddervirt-system"
}

// VirtualMachineBuildReconciler reconciles a VirtualMachineBuild object.
type VirtualMachineBuildReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	RESTConfig  *rest.Config
	BuildLimits *build.BuildLimits

	// VMScheduling sets build VMs' pod requests (build overcommit ratios) and
	// priority class. The zero value reserves the declared resources.
	VMScheduling clone.VMScheduling

	// Recorder emits Kubernetes Events for actions an operator needs to be
	// able to attribute after the fact — currently only the unclonable-build
	// retention cleanup in deleteIfUnclonableTooLong, so it's distinguishable
	// from a user-initiated `kubectl delete vmb` in the event/audit trail. Nil
	// in tests that don't need it; callers must guard with a nil check.
	Recorder events.EventRecorder
}

// +kubebuilder:rbac:groups=ruddervirt.io,resources=virtualmachinebuilds,verbs=get;list;watch;create;update;patch;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=ruddervirt.io,resources=virtualmachinebuilds/status,verbs=get;update;patch,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=ruddervirt.io,resources=virtualmachinebuilds/finalizers,verbs=update,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=ruddervirt.io,resources=virtualmachinenamespaces,verbs=get;list;watch;create;update;patch;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=ruddervirt.io,resources=virtualmachinenamespaces/status,verbs=get;update;patch,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=cdi.kubevirt.io,resources=datavolumes,verbs=get;list;watch;create;update;patch;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=kubevirt.io,resources=kubevirts,verbs=get;list;patch;update
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachines,verbs=get;list;watch;create;update;patch;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachineinstances,verbs=get;list;watch,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=subresources.kubevirt.io,resources=virtualmachineinstances/portforward,verbs=get,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=subresources.kubevirt.io,resources=virtualmachineinstances/vnc,verbs=get,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=kubeovn.io,resources=vpcs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kubeovn.io,resources=subnets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kubeovn.io,resources=vpc-egress-gateways,verbs=get;list;watch;create;update;patch;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=k8s.cni.cncf.io,resources=network-attachment-definitions,verbs=get;list;watch;create;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch,namespace=ruddervirt-system
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch,namespace=ruddervirt-system
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=create,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch;create;delete,namespace=ruddervirt-system
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotcontents,verbs=get;list;watch
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotclasses,verbs=get;list;watch

// reconcileTimeout bounds the entire reconcile cycle so a stuck SSH or
// SPDY connection cannot hang the controller goroutine indefinitely.
const reconcileTimeout = 2 * time.Minute

//nolint:gocyclo // reconciliation state machine with many phases
func (r *VirtualMachineBuildReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, reconcileTimeout)
	defer cancel()

	logger := logf.FromContext(ctx)

	vmBuild := &v1alpha1.VirtualMachineBuild{}
	if err := r.Get(ctx, req.NamespacedName, vmBuild); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Handle deletion via finalizer.
	if !vmBuild.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, vmBuild)
	}

	logger.Info("Reconcile START", "phase", vmBuild.Status.Phase, "message", vmBuild.Status.Message,
		"resourceVersion", vmBuild.ResourceVersion)

	// Add finalizer if not present.
	if !controllerutil.ContainsFinalizer(vmBuild, finalizerName) {
		finalizerPatch := client.RawPatch(types.MergePatchType,
			[]byte(`{"metadata":{"finalizers":["`+finalizerName+`"]}}`))
		if err := r.Patch(ctx, vmBuild, finalizerPatch); err != nil {
			return ctrl.Result{}, fmt.Errorf("adding finalizer: %w", err)
		}
		return ctrl.Result{RequeueAfter: requeueSoon}, nil
	}

	// Initialize: generate BuildID, normalize spec, set initial phase.
	if vmBuild.Status.Phase == "" {
		buildID := namespace.GenerateBuildID()

		// Step 0: Enforce build limits before any spec normalization.
		// Hard limits (VM count, disk count) fail the build immediately.
		// Soft limits (CPU, memory, disk size) clamp and persist.
		if r.BuildLimits != nil {
			limChanged, limMessages, limErr := r.BuildLimits.EnforceLimits(&vmBuild.Spec)
			if limErr != nil {
				// Hard fail — set minimal status so the failure is visible.
				now := metav1.Now()
				vmBuild.Status.Phase = v1alpha1.BuildPhaseFailed
				buildPhaseTransitions.WithLabelValues(string(v1alpha1.BuildPhaseFailed)).Inc()
				vmBuild.Status.StartTime = &metav1.Time{Time: now.Time}
				vmBuild.Status.CompletionTime = &now
				vmBuild.Status.BuildID = buildID
				vmBuild.Status.BuildNamespace = OperatorNamespace()
				vmBuild.Status.VirtualMachineNamespace = buildID
				vmBuild.Status.Message = limErr.Error()
				r.setPhaseCondition(vmBuild, v1alpha1.BuildPhaseFailed)
				r.initVMStatuses(vmBuild)
				if statusErr := r.Status().Update(ctx, vmBuild); statusErr != nil {
					return ctrl.Result{}, fmt.Errorf("setting failed status for build limit: %w", statusErr)
				}
				return ctrl.Result{}, nil
			}
			if limChanged {
				// Persist clamped spec. The Update triggers a requeue so the
				// next reconcile sees the adjusted values.
				for _, msg := range limMessages {
					logger.Info("Build limit enforced", "detail", msg)
				}
				// Store messages as annotation so the status init pass can
				// surface them.
				annotations := vmBuild.GetAnnotations()
				if annotations == nil {
					annotations = map[string]string{}
				}
				annotations["ruddervirt.io/limit-messages"] = strings.Join(limMessages, "; ")
				vmBuild.SetAnnotations(annotations)
				if err := r.Update(ctx, vmBuild); err != nil {
					return ctrl.Result{RequeueAfter: requeueSoon}, nil
				}
				return ctrl.Result{RequeueAfter: requeueSoon}, nil
			}
		}

		// Step 1: Normalize the spec FIRST (before any status writes).
		// This avoids the race where a spec update triggers a concurrent
		// reconcile that overwrites status before buildID is persisted.
		ph := &pendingHandler{client: r.Client}
		specChanged := ph.normalizeNetwork(vmBuild)

		// Pin a stable MAC on every NIC missing one so the existing
		// template-VM topology annotation carries the assignment to
		// clones — without this, libvirt picks a fresh random MAC at
		// boot and the cloned guest sees "new" hardware on every NIC.
		if build.MaterializeMACs(vmBuild) {
			specChanged = true
		}

		// Default EFIFirmware for VMs that need it. A caller may omit this
		// field even when the YAML defines it (zero-value struct).
		// Also normalize disks for buildRef parents: the boot disk is inherited
		// from the parent and the child's listed disks become additional data
		// disks. Gated by an annotation so the inherited boot disk isn't
		// prepended again on later requeues of the initial-setup phase.
		disksNormalized := vmBuild.Annotations[disksNormalizedAnnotation] == "true"
		for i := range vmBuild.Spec.VMs {
			if vmBuild.Spec.VMs[i].EFIFirmware == nil {
				vmBuild.Spec.VMs[i].EFIFirmware = &v1alpha1.EFIFirmware{}
				specChanged = true
			}
			if !disksNormalized {
				if changed, err := r.normalizeBuildRefDisks(ctx, &vmBuild.Spec.VMs[i]); err != nil {
					logger.Error(err, "Failed to normalize disks from parent build", "vm", vmBuild.Spec.VMs[i].Name)
				} else if changed {
					specChanged = true
				}
			}
		}
		if !disksNormalized {
			if vmBuild.Annotations == nil {
				vmBuild.Annotations = map[string]string{}
			}
			vmBuild.Annotations[disksNormalizedAnnotation] = "true"
			specChanged = true
		}

		if specChanged {
			if err := r.Update(ctx, vmBuild); err != nil {
				return ctrl.Result{RequeueAfter: requeueSoon}, nil
			}
			// Spec update replaces in-memory object. Requeue to re-read.
			return ctrl.Result{RequeueAfter: requeueSoon}, nil
		}

		// Step 2: Write status (buildID, phase, etc.) AFTER spec is stable.
		vmBuild.Status.Phase = v1alpha1.BuildPhasePending
		buildPhaseTransitions.WithLabelValues(string(v1alpha1.BuildPhasePending)).Inc()
		vmBuild.Status.StartTime = &metav1.Time{Time: time.Now()}
		vmBuild.Status.Network = nil
		vmBuild.Status.BuildID = buildID
		vmBuild.Status.BuildNamespace = OperatorNamespace()
		vmBuild.Status.VirtualMachineNamespace = buildID
		vmBuild.Status.Message = vmBuild.Annotations["ruddervirt.io/limit-messages"] // may be empty
		vmBuild.Status.CompletionTime = nil
		vmBuild.Status.Conditions = nil
		r.initVMStatuses(vmBuild)
		if err := r.Status().Update(ctx, vmBuild); err != nil {
			return ctrl.Result{}, fmt.Errorf("setting initial status: %w", err)
		}

		return ctrl.Result{RequeueAfter: requeueSoon}, nil
	}

	// Guard: ensure buildID is persisted. If a previous reconcile's status
	// write was lost due to a conflict, the buildID might be empty.
	// Look for an existing VirtualMachineNamespace owned by this build to recover.
	if vmBuild.Status.BuildID == "" && vmBuild.Status.Phase != "" {
		vmnsList := &v1alpha1.VirtualMachineNamespaceList{}
		recovered := ""
		if err := r.List(ctx, vmnsList,
			client.InNamespace(OperatorNamespace()),
			client.MatchingLabels{build.LabelBuild: vmBuild.Name},
		); err == nil {
			recovered = findOwnedVMNS(vmnsList, vmBuild)
		}
		if recovered != "" {
			// Recover buildID from existing VMNS.
			logger.Info("Recovered buildID from existing VirtualMachineNamespace", "buildID", recovered)
			vmBuild.Status.BuildID = recovered
			vmBuild.Status.BuildNamespace = OperatorNamespace()
			vmBuild.Status.VirtualMachineNamespace = recovered
		} else {
			// No VMNS found — generate fresh.
			logger.Info("BuildID missing, generating new")
			vmBuild.Status.BuildID = namespace.GenerateBuildID()
			vmBuild.Status.BuildNamespace = OperatorNamespace()
			vmBuild.Status.VirtualMachineNamespace = vmBuild.Status.BuildID
		}
		if err := r.Status().Update(ctx, vmBuild); err != nil {
			return ctrl.Result{RequeueAfter: requeueSoon}, nil
		}
		return ctrl.Result{RequeueAfter: requeueSoon}, nil
	}

	if build.IsTerminal(vmBuild.Status.Phase) {
		// Best-effort cleanup of expired cached ISOs.
		isoImporter := &build.ISOImporter{Client: r.Client, OperatorNS: OperatorNamespace()}
		ttl := build.DefaultISOCacheTTL
		if vmBuild.Spec.ISOCacheTTL != nil {
			ttl = vmBuild.Spec.ISOCacheTTL.Duration
		}
		_ = isoImporter.CleanupExpiredISOs(ctx, OperatorNamespace(), ttl)

		if vmBuild.Status.Phase == v1alpha1.BuildPhaseFailed {
			if build.DebugMode() {
				logger.Info("Skipping failure cleanup (DEBUG=true); resources retained for inspection")
			} else if wait := failureCleanupDelay(vmBuild); wait > 0 {
				logger.Info("Deferring failure cleanup for retention window", "wait", wait)
				return ctrl.Result{RequeueAfter: wait}, nil
			} else if remaining := r.cleanupBuildResources(ctx, vmBuild); remaining > 0 {
				logger.Info("Build resources still being deleted, requeueing", "remaining", remaining)
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			} else if requeue, err := r.teardownBuildNetworkAndVMNS(ctx, vmBuild); err != nil {
				// Failed builds are kept as queryable records — the CR itself is
				// never deleted here (only deleteIfUnclonableTooLong ever deletes a
				// build CR, and only for Succeeded builds whose template later goes
				// unclonable). Without this step, a Failed build's VPCs, subnets,
				// and VirtualMachineNamespace root leaked forever: they're only
				// otherwise torn down by handleDeletion's ordered teardown, which
				// only runs when the CR is deleted. Confirmed live on rudderusa:
				// ~318 VPCs and ~320 subnets attributable to builds already past
				// FAILURE_RETENTION, out of ~1,242 VPCs total in the cluster.
				logger.Error(err, "Network teardown failed for Failed build, requeueing")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			} else if requeue {
				logger.Info("Failed build's network resources still present, requeueing")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
		}

		if vmBuild.Status.Phase == v1alpha1.BuildPhaseSucceeded {
			return r.reconcileTemplateHealth(ctx, vmBuild)
		}
		return ctrl.Result{}, nil
	}

	// Timeout check — but don't fail a build whose VMs have all already
	// succeeded. The per-VM state machine may not have had a chance to
	// advance the overall build phase yet (e.g. scheduling delays ate the
	// budget, but the actual work finished in time).
	if vmBuild.Spec.Timeout != nil && vmBuild.Status.StartTime != nil {
		if time.Since(vmBuild.Status.StartTime.Time) > vmBuild.Spec.Timeout.Duration {
			if !allVMsSucceeded(vmBuild) {
				logger.Info("Build timed out")
				return r.failBuild(ctx, vmBuild, "build timed out")
			}
			logger.Info("Build timeout reached but all VMs succeeded, allowing completion")
		}
	}

	// Ensure SSH keypair exists for this build.
	sshKeyPair, err := build.EnsureSSHKeySecret(ctx, r.Client, vmBuild)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("ensuring SSH key: %w", err)
	}

	// Build the overall state machine.
	sm := build.NewStateMachine(map[v1alpha1.BuildPhase]build.PhaseHandler{
		v1alpha1.BuildPhasePending:              &pendingHandler{client: r.Client},
		v1alpha1.BuildPhaseNetworking:           &build.NetworkSetup{Client: r.Client, RESTConfig: r.RESTConfig},
		v1alpha1.BuildPhaseBuilding:             &buildingHandler{client: r.Client, restConfig: r.RESTConfig, sshKeyPair: sshKeyPair, scheduling: r.VMScheduling},
		v1alpha1.BuildPhaseCapturingDisks:       &capturingHandler{client: r.Client},
		v1alpha1.BuildPhaseTemplateProvisioning: &build.TemplateProvisioner{Client: r.Client},
	})

	// Deep-snapshot VM statuses before the handler runs so we can detect changes.
	// A shallow copy shares the ProvisionerResults slice, so mutations by
	// the handler would be invisible to the change detector.
	oldVMStatuses := make([]v1alpha1.VMBuildStatus, len(vmBuild.Status.VMStatuses))
	for i, vs := range vmBuild.Status.VMStatuses {
		oldVMStatuses[i] = vs
		oldVMStatuses[i].ProvisionerResults = make([]v1alpha1.ProvisionerResult, len(vs.ProvisionerResults))
		copy(oldVMStatuses[i].ProvisionerResults, vs.ProvisionerResults)
	}

	oldMessage := vmBuild.Status.Message
	nextPhase, err := sm.Step(ctx, vmBuild)
	if err != nil {
		logger.Error(err, "Phase handler error", "phase", vmBuild.Status.Phase)
		if nextPhase == v1alpha1.BuildPhaseFailed {
			return r.failBuild(ctx, vmBuild, err.Error())
		}
		// Don't persist status on non-fatal errors — the next reconcile will pick up
		// fresh state. Persisting here risks overwriting status changes made by a
		// concurrent reconcile (e.g., phase regression from Building to Pending).
		return ctrl.Result{RequeueAfter: requeueInterval}, nil
	}

	phaseChanged := nextPhase != vmBuild.Status.Phase
	if phaseChanged {
		logger.Info("Phase transition", "from", vmBuild.Status.Phase, "to", nextPhase)
		vmBuild.Status.Phase = nextPhase
		buildPhaseTransitions.WithLabelValues(string(nextPhase)).Inc()
		r.setPhaseCondition(vmBuild, nextPhase)

		if build.IsTerminal(nextPhase) {
			now := metav1.Now()
			vmBuild.Status.CompletionTime = &now
		}
	}

	// Check if status actually changed.
	statusChanged := phaseChanged || vmBuild.Status.Message != oldMessage
	if !statusChanged {
		if len(vmBuild.Status.VMStatuses) != len(oldVMStatuses) {
			statusChanged = true
		} else {
			for i, vs := range vmBuild.Status.VMStatuses {
				old := oldVMStatuses[i]
				if old.Phase != vs.Phase || old.OutputDataVolume != vs.OutputDataVolume ||
					old.Message != vs.Message || len(old.ProvisionerResults) != len(vs.ProvisionerResults) {
					statusChanged = true
					break
				}
				for j := range vs.ProvisionerResults {
					if j >= len(old.ProvisionerResults) || old.ProvisionerResults[j].Status != vs.ProvisionerResults[j].Status {
						statusChanged = true
						break
					}
				}
				if statusChanged {
					break
				}
			}
		}
	}

	if statusChanged {
		logger.Info("Persisting status changes",
			"phase", vmBuild.Status.Phase,
			"vmPhases", fmt.Sprintf("%v", func() []string {
				ps := make([]string, 0, len(vmBuild.Status.VMStatuses))
				for _, vs := range vmBuild.Status.VMStatuses {
					ps = append(ps, fmt.Sprintf("%s=%s(%s)", vs.Name, vs.Phase, vs.Message))
				}
				return ps
			}()))
		if err := r.Status().Update(ctx, vmBuild); err != nil {
			if errors.IsConflict(err) {
				logger.Info("Status update conflict, attempting recovery")
				return r.recoverConflict(), nil
			}
			return ctrl.Result{}, fmt.Errorf("updating status: %w", err)
		}
		return ctrl.Result{RequeueAfter: requeueSoon}, nil
	}

	logger.Info("No status changes, requeueing", "phase", vmBuild.Status.Phase)
	return ctrl.Result{RequeueAfter: requeueInterval}, nil
}

// handleDeletion runs cleanup when the build is being deleted.
// Deletion order matters for KubeOVN: subnets must be deleted before the
// namespace (so KubeOVN can release IPs while pods still exist), and subnets
// must be fully gone before VPCs (KubeOVN dependency).
//
//nolint:gocyclo // ordered cleanup with KubeOVN dependency chain
func (r *VirtualMachineBuildReconciler) handleDeletion(ctx context.Context, vmBuild *v1alpha1.VirtualMachineBuild) (ctrl.Result, error) {
	logger := logf.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(vmBuild, finalizerName) {
		return ctrl.Result{}, nil
	}

	// Recover buildID if it wasn't persisted to status.
	if vmBuild.Status.BuildID == "" {
		vmnsList := &v1alpha1.VirtualMachineNamespaceList{}
		if err := r.List(ctx, vmnsList,
			client.InNamespace(OperatorNamespace()),
			client.MatchingLabels{build.LabelBuild: vmBuild.Name},
		); err == nil {
			if recovered := findOwnedVMNS(vmnsList, vmBuild); recovered != "" {
				vmBuild.Status.BuildID = recovered
				vmBuild.Status.BuildNamespace = OperatorNamespace()
				vmBuild.Status.VirtualMachineNamespace = recovered
				logger.Info("Recovered buildID for deletion cleanup", "buildID", vmBuild.Status.BuildID)
			}
		}
	}

	buildID := build.BuildID(vmBuild)
	logger.Info("Running cleanup for build deletion", "buildID", buildID)

	// Step 1: Delete all namespaced resources by build-id label.
	// VMs and pods must be deleted FIRST so KubeOVN can release their IPs
	// before we delete subnets — otherwise KubeOVN's finalizer blocks.
	r.cleanupBuildResources(ctx, vmBuild)

	// Steps 2-3: network + VirtualMachineNamespace teardown, shared with the
	// Failed-build retention cleanup path below (see its comment for why a
	// Failed build — whose CR is never deleted — needs this too).
	if requeue, err := r.teardownBuildNetworkAndVMNS(ctx, vmBuild); err != nil {
		logger.Error(err, "Network teardown failed, requeueing")
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	} else if requeue {
		logger.Info("Network resources still present, requeueing")
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// Strip the finalizer with a metadata-only patch, never a full Update.
	// An Update round-trips the whole object through the Go types, which
	// materializes zero values for fields the stored object never had (e.g.
	// subnets[].cidr: "" on builds created before cidr was required). The API
	// server sees those as *changed* fields, so CRD validation ratcheting no
	// longer exempts them and the write is rejected — leaving a fully
	// cleaned-up CR stuck Terminating forever. A patch that only touches
	// metadata.finalizers leaves the stored spec byte-for-byte as it was, so
	// removal never depends on legacy data validating against the current
	// schema. The optimistic lock turns a concurrent write into a conflict
	// (retried on the next reconcile) instead of a silent clobber.
	base := vmBuild.DeepCopy()
	controllerutil.RemoveFinalizer(vmBuild, finalizerName)
	if err := r.Patch(ctx, vmBuild, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, fmt.Errorf("removing finalizer: %w", err)
	}

	logger.Info("Cleanup complete")
	return ctrl.Result{}, nil
}

// teardownBuildNetworkAndVMNS deletes a build's network infrastructure (VPCs,
// subnets, egress gateways) and its VirtualMachineNamespace root. Used by both
// handleDeletion (Steps 2-3, ordered after cleanupBuildResources so KubeOVN can
// release IPs before subnets are removed) and the Failed-build retention cleanup
// path (which never deletes the build CR itself, so this is the only place that
// ever tears down a Failed build's network topology — see the retention branch's
// comment for why). Returns requeue=true when network teardown hasn't finished
// yet (a stuck KubeOVN finalizer, a transient error) — the caller should retry
// shortly rather than treat this as done.
func (r *VirtualMachineBuildReconciler) teardownBuildNetworkAndVMNS(ctx context.Context, vmBuild *v1alpha1.VirtualMachineBuild) (requeue bool, err error) {
	logger := logf.FromContext(ctx)
	buildID := build.BuildID(vmBuild)

	// Delete every KubeOVN VPC, subnet, and egress gateway for this build,
	// discovered by the build-id label (authoritative — each is labeled at
	// creation) unioned with the names recorded in status. Driving teardown off
	// the label rather than status alone means a lost or never-written status
	// can no longer orphan the network topology, which previously left
	// egress-gateway pods wedged in Init with NoAvailableAddress long after the
	// build was gone. TeardownNetwork deletes in dependency order and
	// force-removes stuck finalizers.
	if buildID != "" {
		var statusVPCs, statusSubnets []string
		if vmBuild.Status.Network != nil {
			statusVPCs = vmBuild.Status.Network.VPCsCreated
			statusSubnets = vmBuild.Status.Network.SubnetsCreated
		}
		sel := map[string]string{build.LabelBuildID: buildID}
		done, err := network.TeardownNetwork(ctx, r.Client, buildID, build.BuildNS(vmBuild), sel, statusVPCs, statusSubnets)
		if err != nil {
			return true, err
		}
		if !done {
			return true, nil
		}
	}

	// Drop this build's subnet CIDRs from the ovn40subnets ipset — but only the
	// ones no other build/clone still declares (labs share CIDRs, and the ipset
	// holds one entry per CIDR). Must run after TeardownNetwork reports done so
	// this build's own subnets no longer count as users. Driven off the spec
	// (not status) so it runs even when status was never populated.
	if vmBuild.Spec.Network != nil {
		for _, subnet := range vmBuild.Spec.Network.Subnets {
			cidr := subnet.CIDR
			if cidr == "" {
				cidr = "10.0.0.0/24"
			}
			if err := network.RemoveIPSetEntryIfUnused(ctx, r.Client, r.RESTConfig, cidr); err != nil {
				logger.Error(err, "Failed to remove subnet CIDR from ovn40subnets ipset", "cidr", cidr)
			}
		}
	}

	// Delete the VirtualMachineNamespace CR.
	if buildID != "" && vmBuild.Status.VirtualMachineNamespace != "" {
		vmns := &v1alpha1.VirtualMachineNamespace{}
		vmns.Name = vmBuild.Status.VirtualMachineNamespace
		vmns.Namespace = build.BuildNS(vmBuild)
		if err := r.Delete(ctx, vmns); err != nil && !errors.IsNotFound(err) {
			logger.Error(err, "Failed to delete VirtualMachineNamespace")
		}
	}

	return false, nil
}

// normalizeBuildRefDisks adjusts the disk list for a VM whose source is another
// build (source.buildRef). ALL of the parent's disks are inherited — the boot
// disk so its bus matches what the OS was installed on (e.g. a Windows image
// built on SCSI won't BSOD with INACCESSIBLE_BOOT_DEVICE when booted on
// VirtIO), and any secondary/data disks the parent declared so their content
// (each captured to its own output DataVolume by DiskCapturer, and cloned
// forward by resolveBuildRef in internal/build/source.go) also survives the
// layer boundary. Every disk the child specifies itself is treated as an
// ADDITIONAL data disk placed after the inherited disks. For non-buildRef
// sources the disk list is left unchanged (the VM's own first disk is the
// boot disk).
//
// This mutates vmSpec.Disks and must run exactly once; the caller gates it with
// disksNormalizedAnnotation. Returns (changed, error).
func (r *VirtualMachineBuildReconciler) normalizeBuildRefDisks(ctx context.Context, vmSpec *v1alpha1.BuildVM) (bool, error) {
	if vmSpec.Source.BuildRef == nil {
		return false, nil // boot disk comes from the VM's own first disk
	}

	ref := vmSpec.Source.BuildRef
	refNS := ref.Namespace
	if refNS == "" {
		refNS = "ruddervirt-system" // TODO: use build.Namespace once available
	}

	parent := &v1alpha1.VirtualMachineBuild{}
	if err := r.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: refNS}, parent); err != nil {
		return false, fmt.Errorf("looking up parent build %s: %w", ref.Name, err)
	}

	// Find the parent VM spec.
	parentVMName := ref.VMName
	if parentVMName == "" && len(parent.Spec.VMs) == 1 {
		parentVMName = parent.Spec.VMs[0].Name
	}

	var parentVM *v1alpha1.BuildVM
	for i := range parent.Spec.VMs {
		if parent.Spec.VMs[i].Name == parentVMName {
			parentVM = &parent.Spec.VMs[i]
			break
		}
	}
	if parentVM == nil {
		return false, fmt.Errorf("parent build %s has no VM %q", ref.Name, parentVMName)
	}

	parentDisks := build.DefaultDisks(parentVM)

	// The inherited disks and the child's own additional disks must have
	// distinct names, otherwise KubeVirt rejects the VM for duplicate volume
	// names.
	for _, d := range vmSpec.Disks {
		for _, pd := range parentDisks {
			if d.Name == pd.Name {
				return false, fmt.Errorf(
					"VM %s: additional disk %q collides with an inherited parent disk name; rename it",
					vmSpec.Name, d.Name)
			}
		}
	}

	vmSpec.Disks = append(append([]v1alpha1.BuildDisk{}, parentDisks...), vmSpec.Disks...)
	return true, nil
}

// findOwnedVMNS returns the name of the VirtualMachineNamespace whose
// Spec.OwnerRef points at this exact build (by name and namespace), or ""
// if none matches. vmnsList is typically pre-filtered by the LabelBuild
// label, but that label alone isn't unique across tenant namespaces — two
// VirtualMachineBuild CRs in different namespaces can share the same
// .metadata.name — so the owner ref is checked to avoid recovering (and
// later cleaning up) another build's VirtualMachineNamespace.
func findOwnedVMNS(vmnsList *v1alpha1.VirtualMachineNamespaceList, vmBuild *v1alpha1.VirtualMachineBuild) string {
	for i := range vmnsList.Items {
		ref := vmnsList.Items[i].Spec.OwnerRef
		if ref != nil && ref.Name == vmBuild.Name && ref.Namespace == vmBuild.Namespace {
			return vmnsList.Items[i].Name
		}
	}
	return ""
}

// allVMsSucceeded returns true if every VM in the build has reached the
// Succeeded phase. Used by the timeout check to avoid failing a build that
// has actually completed but whose overall phase hasn't been advanced yet.
func allVMsSucceeded(vmBuild *v1alpha1.VirtualMachineBuild) bool {
	if len(vmBuild.Status.VMStatuses) == 0 {
		return false
	}
	for _, vs := range vmBuild.Status.VMStatuses {
		if vs.Phase != v1alpha1.VMPhaseSucceeded {
			return false
		}
	}
	return true
}

// failureCleanupDelay returns how long the controller should wait before
// tearing down a Failed build's resources, so coordinator logs are inspectable
// post-mortem. Returns 0 (cleanup now) when retention is disabled, the build
// has no CompletionTime, or the retention window has already elapsed.
func failureCleanupDelay(vmBuild *v1alpha1.VirtualMachineBuild) time.Duration {
	retention := build.FailureRetention()
	if retention <= 0 || vmBuild.Status.CompletionTime == nil {
		return 0
	}
	remaining := retention - time.Since(vmBuild.Status.CompletionTime.Time)
	if remaining <= 0 {
		return 0
	}
	return remaining
}

func (r *VirtualMachineBuildReconciler) initVMStatuses(vmBuild *v1alpha1.VirtualMachineBuild) {
	vmBuild.Status.VMStatuses = make([]v1alpha1.VMBuildStatus, len(vmBuild.Spec.VMs))
	for i, vm := range vmBuild.Spec.VMs {
		vmBuild.Status.VMStatuses[i] = v1alpha1.VMBuildStatus{
			Name:  vm.Name,
			Phase: v1alpha1.VMPhasePending,
		}
	}
	// Reset network status to prevent stale data from previous builds.
	vmBuild.Status.Network = nil
}

//nolint:gocyclo // stale-phase guard logic requires many comparisons
func (r *VirtualMachineBuildReconciler) failBuild(ctx context.Context, vmBuild *v1alpha1.VirtualMachineBuild, message string) (ctrl.Result, error) {
	logger := logf.FromContext(ctx)
	logger.Info("FAILBUILD CALLED", "message", message, "currentPhase", vmBuild.Status.Phase)

	// Re-fetch the latest version to avoid stale resourceVersion conflicts.
	key := types.NamespacedName{Name: vmBuild.Name, Namespace: vmBuild.Namespace}
	latest := &v1alpha1.VirtualMachineBuild{}
	if err := r.Get(ctx, key, latest); err != nil {
		return ctrl.Result{}, fmt.Errorf("re-fetching for failBuild: %w", err)
	}

	// Guard: if the latest object has already progressed past this reconcile's
	// view, another reconcile already advanced the state. Don't regress to Failed.
	if latest.Status.Phase != vmBuild.Status.Phase {
		logger.Info("failBuild: latest phase differs from reconcile phase, skipping",
			"latestPhase", latest.Status.Phase, "reconcilePhase", vmBuild.Status.Phase)
		return ctrl.Result{RequeueAfter: requeueSoon}, nil
	}
	// Also check VM-level phases: if any VM has progressed forward beyond
	// what this reconcile saw, the handler's failure is stale. But if the
	// stale phase is Failed, that's the handler signaling an error — allow it.
	for i := range latest.Status.VMStatuses {
		if i >= len(vmBuild.Status.VMStatuses) {
			break
		}
		latestVM := latest.Status.VMStatuses[i]
		staleVM := vmBuild.Status.VMStatuses[i]
		if latestVM.Phase != staleVM.Phase && staleVM.Phase != v1alpha1.VMPhaseFailed {
			logger.Info("failBuild: VM phase diverged, skipping",
				"vm", latestVM.Name, "latestVMPhase", latestVM.Phase, "staleVMPhase", staleVM.Phase)
			return ctrl.Result{RequeueAfter: requeueSoon}, nil
		}
	}

	latest.Status.Phase = v1alpha1.BuildPhaseFailed
	buildPhaseTransitions.WithLabelValues(string(v1alpha1.BuildPhaseFailed)).Inc()
	// Truncate message to fit Kubernetes condition limits (32KB max).
	// Keep the tail — the error reason is usually at the end.
	if len(message) > 8000 {
		message = "(truncated) ..." + message[len(message)-8000:]
	}
	latest.Status.Message = message
	now := metav1.Now()
	latest.Status.CompletionTime = &now
	meta.SetStatusCondition(&latest.Status.Conditions, metav1.Condition{
		Type: statusFailed, Status: metav1.ConditionTrue,
		Reason: "BuildFailed", Message: message, LastTransitionTime: now,
	})
	if err := r.Status().Update(ctx, latest); err != nil {
		if errors.IsConflict(err) {
			logger.Info("failBuild: status update conflict, will retry")
			return ctrl.Result{RequeueAfter: requeueSoon}, nil
		}
		logger.Error(err, "FAILBUILD STATUS UPDATE FAILED")
		return ctrl.Result{}, fmt.Errorf("updating failed status: %w", err)
	}
	logger.Info("FAILBUILD STATUS UPDATE SUCCEEDED")
	return ctrl.Result{}, nil
}

// cleanupBuildResources deletes all namespaced resources associated with a
// build by label. Called both on failure (to free cluster resources) and
// during CR deletion (as the first step of the finalizer). Network
// infrastructure (VPCs, subnets) is NOT deleted here — that requires the
// ordered teardown in handleDeletion.
func (r *VirtualMachineBuildReconciler) cleanupBuildResources(ctx context.Context, vmBuild *v1alpha1.VirtualMachineBuild) int {
	logger := logf.FromContext(ctx)
	buildID := build.BuildID(vmBuild)
	if buildID == "" {
		return 0
	}
	buildNS := build.BuildNS(vmBuild)

	logger.Info("Deleting build resources by label", "buildID", buildID, "namespace", buildNS)

	listOpts := []client.ListOption{
		client.InNamespace(buildNS),
		client.MatchingLabels{build.LabelBuildID: buildID},
	}

	// Delete CDI importer pods (and their populator "prime" PVCs) first. These
	// are created by CDI without our build-id label, so the label-driven pass
	// below misses them; normally they're reaped via owner-reference GC
	// (target PVC -> prime PVC -> importer pod), but a failed import can break
	// that chain, leaving an importer-prime-* pod that retries and errors
	// forever. Running this before we delete the labeled target PVCs lets us
	// resolve their UIDs (the importer-prime-<uid> pods are named after them)
	// and releases the prime PVC before we remove it.
	remaining := r.cleanupImporterPods(ctx, buildNS, buildID)

	for _, gvk := range []schema.GroupVersionKind{
		{Group: groupKubeVirt, Version: "v1", Kind: kindVirtualMachineInstance},
		{Group: groupKubeVirt, Version: "v1", Kind: kindVirtualMachine},
		{Group: "", Version: "v1", Kind: "Pod"},
		{Group: "batch", Version: "v1", Kind: "Job"},
		{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataVolume"},
		// Base snapshots created by the clone controller inherit this build's
		// build-id label, so they are cleaned up here with the build rather than
		// leaking (their lifecycle is the build's, not any single clone's).
		{Group: groupSnapshot, Version: "v1", Kind: kindVolumeSnapshot},
		{Group: "", Version: "v1", Kind: kindPersistentVolumeClaim},
		{Group: "", Version: "v1", Kind: "Secret"},
		{Group: "", Version: "v1", Kind: "ConfigMap"},
		{Group: "k8s.cni.cncf.io", Version: "v1", Kind: "NetworkAttachmentDefinition"},
	} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk)
		if err := r.List(ctx, list, listOpts...); err != nil {
			logger.Error(err, "Failed to list resources for cleanup", "gvk", gvk)
			continue
		}
		for i := range list.Items {
			if err := r.Delete(ctx, &list.Items[i]); err != nil && !errors.IsNotFound(err) {
				logger.Error(err, "Failed to delete resource", "gvk", gvk, "name", list.Items[i].GetName())
			}
			remaining++
		}
	}

	if vmBuild.Status.Network != nil {
		for _, vpcName := range vmBuild.Status.Network.VPCsCreated {
			gwName := vpcName + "-egress"
			if err := network.DeleteEgressGateway(ctx, r.Client, gwName, buildNS); err != nil {
				logger.Error(err, "Failed to delete egress gateway", "gateway", gwName)
			}
		}
	}

	return remaining
}

// cleanupImporterPods deletes the CDI importer pods (and orphaned populator
// "prime" PVCs) that belong to a build. CDI creates these without aileron's
// build-id label, so cleanupBuildResources' label-driven deletion misses them;
// for a failed import the owner-reference GC chain that would otherwise reap
// them can break, leaving an importer-prime-<uid> pod retrying and erroring
// indefinitely. Returns the number of importer objects a delete was issued for
// so the caller keeps requeueing until they are gone.
func (r *VirtualMachineBuildReconciler) cleanupImporterPods(ctx context.Context, buildNS, buildID string) int {
	logger := logf.FromContext(ctx)

	// The build's target PVCs carry our build-id label (CDI copies the
	// DataVolume's labels onto the PVC it provisions). We match importer pods
	// to the build by these PVCs' names and UIDs.
	pvcList := &unstructured.UnstructuredList{}
	pvcList.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: kindPersistentVolumeClaim})
	if err := r.List(ctx, pvcList, client.InNamespace(buildNS), client.MatchingLabels{build.LabelBuildID: buildID}); err != nil {
		logger.Error(err, "Failed to list PVCs for importer cleanup")
		return 0
	}
	pvcNames := make(map[string]bool, len(pvcList.Items))
	pvcUIDs := make(map[string]bool, len(pvcList.Items))
	for i := range pvcList.Items {
		pvcNames[pvcList.Items[i].GetName()] = true
		pvcUIDs[string(pvcList.Items[i].GetUID())] = true
	}
	if len(pvcNames) == 0 {
		return 0
	}

	remaining := 0

	// Delete importer pods created for one of the build's PVCs.
	podList := &unstructured.UnstructuredList{}
	podList.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Pod"})
	if err := r.List(ctx, podList, client.InNamespace(buildNS), client.MatchingLabels{"app": cdiImporterAppLabel}); err != nil {
		logger.Error(err, "Failed to list importer pods for cleanup")
	} else {
		for i := range podList.Items {
			pod := &podList.Items[i]
			if !importerPodBelongsToBuild(pod, pvcNames, pvcUIDs) {
				continue
			}
			if err := r.Delete(ctx, pod); err != nil && !errors.IsNotFound(err) {
				logger.Error(err, "Failed to delete importer pod", "pod", pod.GetName())
			} else {
				logger.Info("Deleted orphaned CDI importer pod", "pod", pod.GetName(), "buildID", buildID)
			}
			remaining++
		}
	}

	// Delete the populator "prime" PVCs (prime-<target-pvc-uid>) that back the
	// importer-prime pods. CDI creates them without our label, so they won't be
	// caught by the label-driven PVC deletion; deleting the importer pod above
	// first means pvc-protection no longer pins them.
	for uid := range pvcUIDs {
		primePVC := &unstructured.Unstructured{}
		primePVC.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: kindPersistentVolumeClaim})
		primePVC.SetNamespace(buildNS)
		primePVC.SetName("prime-" + uid)
		if err := r.Delete(ctx, primePVC); err != nil {
			if !errors.IsNotFound(err) {
				logger.Error(err, "Failed to delete prime PVC", "pvc", primePVC.GetName())
			}
			continue
		}
		remaining++
	}

	return remaining
}

// importerPodBelongsToBuild reports whether a CDI importer pod was created for
// one of the build's target PVCs. It recognizes the populator importer
// (importer-prime-<target-pvc-uid>, matched by the UID in the pod name or an
// owner reference) and the legacy importer (importer-<pvc-name>, matched by the
// importPvcName annotation).
func importerPodBelongsToBuild(pod *unstructured.Unstructured, pvcNames, pvcUIDs map[string]bool) bool {
	if name := pod.GetAnnotations()[cdiImportPVCNameAnnotation]; name != "" && pvcNames[name] {
		return true
	}
	podName := pod.GetName()
	for uid := range pvcUIDs {
		if strings.Contains(podName, uid) {
			return true
		}
	}
	for _, ref := range pod.GetOwnerReferences() {
		if pvcUIDs[string(ref.UID)] {
			return true
		}
	}
	return false
}

func (r *VirtualMachineBuildReconciler) recoverConflict() ctrl.Result {
	return ctrl.Result{RequeueAfter: requeueSoon}
}

// templateHealthRequeue is the backstop poll interval for re-checking a
// Succeeded build's template health. Deletions of the template VM, its
// output PVC, or its base VolumeSnapshot are caught immediately via the
// Watches in SetupWithManager; this requeue only covers cases the watch
// can't see (e.g. a PV disappearing out from under a still-Bound PVC).
const templateHealthRequeue = 20 * time.Minute

// reconcileTemplateHealth evaluates and, if changed, persists whether a
// Succeeded build's template can still back a clone, then deletes the build
// once it has stayed unclonable past the retention window — otherwise a
// fleet of dead templates accumulates forever (only a clone attempt, which
// may never come, would ever surface the problem). It never runs for
// non-Succeeded builds — see the BuildPhaseSucceeded guard at the call site.
func (r *VirtualMachineBuildReconciler) reconcileTemplateHealth(ctx context.Context, vmBuild *v1alpha1.VirtualMachineBuild) (ctrl.Result, error) {
	logger := logf.FromContext(ctx)

	health, err := clone.CheckTemplateHealth(ctx, r.Client, vmBuild.Namespace, vmBuild.Name)
	if err != nil {
		logger.Error(err, "checking template health")
		return ctrl.Result{RequeueAfter: requeueInterval}, nil
	}

	// current tracks whichever object carries the up-to-date Clonable
	// condition — vmBuild itself when the verdict didn't change, or the
	// freshly-written latest otherwise — so the retention check below always
	// reads an accurate LastTransitionTime regardless of which path ran.
	current := vmBuild

	if !templateHealthUnchanged(vmBuild.Status.TemplateHealth, &health) {
		// Re-fetch the latest version before writing to avoid clobbering a
		// concurrent reconcile's status update, mirroring failBuild's pattern.
		key := types.NamespacedName{Name: vmBuild.Name, Namespace: vmBuild.Namespace}
		latest := &v1alpha1.VirtualMachineBuild{}
		if err := r.Get(ctx, key, latest); err != nil {
			return ctrl.Result{}, fmt.Errorf("re-fetching for template health update: %w", err)
		}
		if latest.Status.Phase != v1alpha1.BuildPhaseSucceeded {
			// Build regressed/advanced under us since this reconcile started; the
			// next Succeeded-phase reconcile will re-evaluate.
			return ctrl.Result{}, nil
		}

		latest.Status.TemplateHealth = &health
		condStatus, reason := metav1.ConditionTrue, "TemplateClonable"
		if !health.Clonable {
			condStatus, reason = metav1.ConditionFalse, "TemplateUnclonable"
		}
		meta.SetStatusCondition(&latest.Status.Conditions, metav1.Condition{
			Type:    v1alpha1.ConditionClonable,
			Status:  condStatus,
			Reason:  reason,
			Message: health.Message,
		})

		if err := r.Status().Update(ctx, latest); err != nil {
			if errors.IsConflict(err) {
				logger.Info("Template health status update conflict, retrying")
				return r.recoverConflict(), nil
			}
			return ctrl.Result{}, fmt.Errorf("updating template health status: %w", err)
		}
		logger.Info("Template health updated", "clonable", health.Clonable, "missing", health.Missing)
		current = latest
	}

	deleted, err := r.deleteIfUnclonableTooLong(ctx, current)
	if err != nil {
		return ctrl.Result{}, err
	}
	if deleted {
		// The Delete call set DeletionTimestamp; the resulting event re-enters
		// Reconcile through the finalizer-driven handleDeletion path, which
		// tears down the build's namespace/resources the same way a manual
		// `kubectl delete vmb` would. No further requeue needed here.
		return ctrl.Result{}, nil
	}

	return ctrl.Result{RequeueAfter: templateHealthRequeue}, nil
}

// deleteIfUnclonableTooLong deletes vmBuild once its Clonable condition has
// been False for at least build.FailureRetention() — the timer starts at
// cond.LastTransitionTime (when the template actually went unclonable), NOT
// Status.CompletionTime (when the build finished, which can be months
// earlier and would otherwise erase the grace period entirely). That mirrors
// how failureCleanupDelay anchors Failed-build retention on CompletionTime
// because for THAT path completion and the failure are the same moment; here
// they aren't, so a different anchor is required. FailureRetention() defaults
// to 0 (immediate cleanup) when FAILURE_RETENTION is unset, matching the
// existing Failed-build semantics.
//
// A deletion this triggers is logged, published as a Kubernetes Event on the
// build, and counted in buildsDeletedUnclonable — a mass flip (e.g. every
// pre-existing unclonable build on a fleet transitioning at once right after
// this feature ships) must be distinguishable from user-initiated deletes
// without grepping logs. Returns true if a delete was issued.
func (r *VirtualMachineBuildReconciler) deleteIfUnclonableTooLong(ctx context.Context, vmBuild *v1alpha1.VirtualMachineBuild) (bool, error) {
	logger := logf.FromContext(ctx)

	if build.DebugMode() {
		return false, nil
	}
	cond := meta.FindStatusCondition(vmBuild.Status.Conditions, v1alpha1.ConditionClonable)
	if cond == nil || cond.Status != metav1.ConditionFalse {
		return false, nil
	}
	if time.Since(cond.LastTransitionTime.Time) < build.FailureRetention() {
		return false, nil
	}

	reason := fmt.Sprintf("template unclonable since %s (retention %s): %s",
		cond.LastTransitionTime.Format(time.RFC3339), build.FailureRetention(), cond.Message)
	logger.Info("Deleting build whose template has stayed unclonable past the retention window",
		"unclonableSince", cond.LastTransitionTime, "retention", build.FailureRetention())
	if r.Recorder != nil {
		r.Recorder.Eventf(vmBuild, nil, corev1.EventTypeWarning, "TemplateUnclonableCleanup", "Delete", reason)
	}
	if err := r.Delete(ctx, vmBuild); err != nil && !errors.IsNotFound(err) {
		return false, fmt.Errorf("deleting unclonable build: %w", err)
	}
	buildsDeletedUnclonable.Inc()
	return true, nil
}

// templateHealthUnchanged reports whether old and new verdicts are
// equivalent, ignoring CheckedAt — used to avoid steady status churn across
// a fleet of healthy templates re-checked every templateHealthRequeue.
func templateHealthUnchanged(old *v1alpha1.TemplateHealth, next *v1alpha1.TemplateHealth) bool {
	if old == nil {
		return false
	}
	if old.Clonable != next.Clonable || old.Message != next.Message {
		return false
	}
	if len(old.Missing) != len(next.Missing) {
		return false
	}
	for i := range old.Missing {
		if old.Missing[i] != next.Missing[i] {
			return false
		}
	}
	return true
}

func (r *VirtualMachineBuildReconciler) setPhaseCondition(vmBuild *v1alpha1.VirtualMachineBuild, phase v1alpha1.BuildPhase) {
	now := metav1.Now()
	var condType, reason, message string
	switch phase {
	case v1alpha1.BuildPhaseBuilding:
		condType = v1alpha1.ConditionNetworkReady
		reason = "NetworkReady"
		message = "KubeOVN network topology is ready"
	case v1alpha1.BuildPhaseCapturingDisks:
		condType = v1alpha1.ConditionAllVMsReady
		reason = "AllVMsProvisioned"
		message = "All VMs have been provisioned and shut down"
	case v1alpha1.BuildPhaseTemplateProvisioning:
		condType = v1alpha1.ConditionDisksCapture
		reason = "DisksCaptured"
		message = "All VM disks cloned to output DataVolumes"
	case v1alpha1.BuildPhaseSucceeded:
		condType = v1alpha1.ConditionTemplateProvisioned
		reason = "TemplateProvisioned"
		message = "Template VMs created and ephemeral resources cleaned up"
	default:
		return
	}
	meta.SetStatusCondition(&vmBuild.Status.Conditions, metav1.Condition{
		Type: condType, Status: metav1.ConditionTrue,
		Reason: reason, Message: message, LastTransitionTime: now,
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *VirtualMachineBuildReconciler) SetupWithManager(mgr ctrl.Manager) error {
	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(schema.GroupVersionKind{Group: groupKubeVirt, Version: "v1", Kind: kindVirtualMachine})

	snap := &unstructured.Unstructured{}
	snap.SetGroupVersionKind(schema.GroupVersionKind{Group: groupSnapshot, Version: "v1", Kind: kindVolumeSnapshot})

	// Only template VMs matter for template health — build-phase VMs carry
	// the same LabelBuild/LabelBuildNamespace labels but churn constantly
	// while the build is still in flight, and are already reconciled every
	// requeueInterval regardless.
	templateVMOnly := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetLabels()[build.LabelComponent] == "template"
	})

	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.VirtualMachineBuild{}).
		Watches(vm, handler.EnqueueRequestsFromMapFunc(templateResourceToBuild), builder.WithPredicates(templateVMOnly)).
		Watches(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(templateResourceToBuild)).
		Watches(snap, handler.EnqueueRequestsFromMapFunc(templateResourceToBuild)).
		Named("virtualmachinebuild").
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: 10}).
		Complete(r)
}

// templateResourceToBuild maps a template VM/PVC/VolumeSnapshot back to the
// VirtualMachineBuild that owns it, using the build.LabelBuild /
// build.LabelBuildNamespace labels every such resource carries — no List
// needed (unlike vmiToClone in virtualmachineclone_controller.go, whose
// watched objects don't carry the owning CR's own name+namespace directly).
// Delete events retain the deleted object's labels, so a reaped template VM,
// output PVC, or base VolumeSnapshot re-enqueues its build within seconds.
func templateResourceToBuild(_ context.Context, obj client.Object) []ctrl.Request {
	labels := obj.GetLabels()
	name := labels[build.LabelBuild]
	ns := labels[build.LabelBuildNamespace]
	if name == "" || ns == "" {
		return nil
	}
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}}}
}

// =============================================================================
// Phase Handlers
// =============================================================================

// pendingHandler validates, creates the child namespace, and transitions to Networking.
type pendingHandler struct {
	client client.Client
}

const autoVPCName = "vpc"

func (h *pendingHandler) Handle(ctx context.Context, vmBuild *v1alpha1.VirtualMachineBuild) (v1alpha1.BuildPhase, error) {
	logger := logf.FromContext(ctx)

	if len(vmBuild.Spec.VMs) == 0 {
		return v1alpha1.BuildPhaseFailed, fmt.Errorf("spec.vms must contain at least one VM")
	}
	for _, vm := range vmBuild.Spec.VMs {
		src := vm.Source
		if src.URL == "" && src.SourcePVC == nil && src.ContainerDisk == "" && src.BuildRef == nil && !src.Blank {
			return v1alpha1.BuildPhaseFailed, fmt.Errorf("VM %s: no source specified (set url, sourcePvc, containerDisk, blank, or buildRef)", vm.Name)
		}
		for i, iso := range vm.ISOs {
			if iso.URL == "" {
				return v1alpha1.BuildPhaseFailed, fmt.Errorf("VM %s: iso[%d].url is required", vm.Name, i)
			}
		}
	}
	if err := build.ValidateFiles(vmBuild); err != nil {
		return v1alpha1.BuildPhaseFailed, err
	}
	// All VMs are automatically captured — no output validation needed.

	// Create the VirtualMachineNamespace CR if it doesn't exist.
	// BuildID was already set during initialization.
	buildID := vmBuild.Status.BuildID
	vmnsName := vmBuild.Status.VirtualMachineNamespace
	if vmnsName != "" {
		vmns := &v1alpha1.VirtualMachineNamespace{}
		vmns.Name = vmnsName
		vmns.Namespace = OperatorNamespace()
		vmns.Spec = v1alpha1.VirtualMachineNamespaceSpec{
			OwnerRef: &v1alpha1.VirtualMachineNamespaceOwnerRef{
				Kind:      kindVirtualMachineBuild,
				Name:      vmBuild.Name,
				Namespace: vmBuild.Namespace,
			},
		}
		vmns.Labels = map[string]string{
			build.LabelBuildID: buildID,
			build.LabelBuild:   vmBuild.Name,
		}
		if err := h.client.Create(ctx, vmns); err != nil {
			if !errors.IsAlreadyExists(err) {
				return v1alpha1.BuildPhaseFailed, fmt.Errorf("creating VirtualMachineNamespace: %w", err)
			}
		}
		logger.Info("Ensured VirtualMachineNamespace", "vmns", vmnsName, "buildID", buildID)
	}

	// Network spec was already normalized during initialization.
	if err := validateNetworkSpec(vmBuild); err != nil {
		return v1alpha1.BuildPhaseFailed, err
	}

	if vmBuild.Spec.Network != nil && (len(vmBuild.Spec.Network.VPCs) > 0 || len(vmBuild.Spec.Network.Subnets) > 0) {
		return v1alpha1.BuildPhaseNetworking, nil
	}
	return v1alpha1.BuildPhaseBuilding, nil
}

// validateNetworkSpec checks the build's network references and per-subnet
// constraints (VPC refs, unmanaged-subnet rules, VM/override NIC assignments).
// Returns a non-nil error describing the first problem, which the caller
// surfaces by failing the build.
func validateNetworkSpec(vmBuild *v1alpha1.VirtualMachineBuild) error {
	if vmBuild.Spec.Network == nil {
		return nil
	}
	vpcNames := make(map[string]bool)
	for _, vpc := range vmBuild.Spec.Network.VPCs {
		vpcNames[vpc.Name] = true
	}
	subnetsByName := make(map[string]*v1alpha1.Subnet, len(vmBuild.Spec.Network.Subnets))
	for i := range vmBuild.Spec.Network.Subnets {
		subnet := &vmBuild.Spec.Network.Subnets[i]
		subnetsByName[subnet.Name] = subnet
		if !vpcNames[subnet.VPC] {
			return fmt.Errorf("subnet %q references unknown VPC %q", subnet.Name, subnet.VPC)
		}
		// Keyed on the base spec flag (not the build override): the constraints
		// protect the clone-time unmanaged realization, which clones inherit
		// regardless of how the build itself was overridden.
		if subnet.Unmanaged {
			// The guest gateway owns DHCP/DNS on unmanaged segments, and the
			// CIDR must leave room to park OVN's mandatory gateway router port
			// away from the guest gateway (see SubnetSpec.ApplyUnmanaged).
			if subnet.DNS != "" {
				return fmt.Errorf("subnet %q: dns has no effect on unmanaged subnets (the guest gateway serves DHCP/DNS); remove it", subnet.Name)
			}
			if _, err := network.UnmanagedGateway(subnet.CIDR); err != nil {
				return fmt.Errorf("subnet %q: %w", subnet.Name, err)
			}
		}
	}
	for _, vm := range vmBuild.Spec.VMs {
		if err := validateVMNICs(vm.Name, "", vm.NICs, subnetsByName); err != nil {
			return err
		}
	}
	if vmBuild.Spec.BuildOverrides != nil {
		for _, o := range vmBuild.Spec.BuildOverrides.VMs {
			if len(o.NICs) == 0 {
				continue
			}
			if err := validateVMNICs(o.Name, "override ", o.NICs, subnetsByName); err != nil {
				return err
			}
		}
		for _, o := range vmBuild.Spec.BuildOverrides.Subnets {
			if _, ok := subnetsByName[o.Name]; !ok {
				return fmt.Errorf("buildOverrides subnet %q does not match any spec.network.subnets[]", o.Name)
			}
		}
	}
	return nil
}

// validateVMNICs checks a NIC list against the build's defined subnets. scope
// is a free-text label ("" for base spec, "override " for buildOverrides) that
// gets woven into error messages so the operator knows which list to fix.
func validateVMNICs(vmName, scope string, nics []v1alpha1.VMNIC, subnetsByName map[string]*v1alpha1.Subnet) error {
	slotOwners := make(map[int]string)
	for _, nic := range nics {
		subnet, ok := subnetsByName[nic.Subnet]
		if !ok {
			return fmt.Errorf("VM %s %sNIC %s references unknown subnet %q", vmName, scope, nic.Name, nic.Subnet)
		}
		if nic.Slot != 0 {
			if prev, dup := slotOwners[nic.Slot]; dup {
				return fmt.Errorf("VM %s %sNICs %s and %s both claim slot %d", vmName, scope, prev, nic.Name, nic.Slot)
			}
			slotOwners[nic.Slot] = nic.Name
		}
		if nic.IP == "" {
			continue
		}
		ip := net.ParseIP(nic.IP)
		if ip == nil {
			return fmt.Errorf("VM %s %sNIC %s has invalid IP %q", vmName, scope, nic.Name, nic.IP)
		}
		_, cidr, err := net.ParseCIDR(subnet.CIDR)
		if err != nil {
			return fmt.Errorf("subnet %q has invalid CIDR %q: %w", subnet.Name, subnet.CIDR, err)
		}
		if !cidr.Contains(ip) {
			return fmt.Errorf("VM %s %sNIC %s IP %s is not within subnet %q CIDR %s", vmName, scope, nic.Name, nic.IP, subnet.Name, subnet.CIDR)
		}
	}
	return nil
}

// normalizeNetwork fills in defaults for the network spec.
// All VMs MUST have at least one NIC (no masquerade). If a VM has no NICs,
// inject a default subnet and NIC.
func (h *pendingHandler) normalizeNetwork(vmBuild *v1alpha1.VirtualMachineBuild) bool {
	logger := logf.Log.WithName("normalize-network")
	changed := false

	// Ensure every VM has at least one NIC — inject default subnet if needed.
	needsDefaultSubnet := false
	for _, vm := range vmBuild.Spec.VMs {
		if len(vm.NICs) == 0 {
			needsDefaultSubnet = true
			break
		}
	}

	if needsDefaultSubnet {
		logger.Info("Injecting default network for VMs without NICs")
		if vmBuild.Spec.Network == nil {
			vmBuild.Spec.Network = &v1alpha1.Network{}
		}
		// Check if "default" subnet already exists.
		hasDefault := false
		for _, s := range vmBuild.Spec.Network.Subnets {
			if s.Name == defaultSubnetName {
				hasDefault = true
				break
			}
		}
		if !hasDefault {
			vmBuild.Spec.Network.Subnets = append(vmBuild.Spec.Network.Subnets, v1alpha1.Subnet{
				Name: defaultSubnetName,
				CIDR: "10.0.0.0/24",
			})
			changed = true
		}
		for i := range vmBuild.Spec.VMs {
			if len(vmBuild.Spec.VMs[i].NICs) == 0 {
				vmBuild.Spec.VMs[i].NICs = append(vmBuild.Spec.VMs[i].NICs, v1alpha1.VMNIC{
					Name:   defaultInterfaceName,
					Subnet: defaultSubnetName,
				})
				changed = true
			}
		}
	}

	hasSubnets := vmBuild.Spec.Network != nil && len(vmBuild.Spec.Network.Subnets) > 0
	if !hasSubnets {
		return changed
	}

	// Auto-create the build VPC if any subnet lacks a vpc reference.
	needsAutoVPC := false
	for _, subnet := range vmBuild.Spec.Network.Subnets {
		if subnet.VPC == "" {
			needsAutoVPC = true
			break
		}
	}
	if needsAutoVPC {
		hasAutoVPC := false
		for _, vpc := range vmBuild.Spec.Network.VPCs {
			if vpc.Name == autoVPCName {
				hasAutoVPC = true
				break
			}
		}
		if !hasAutoVPC {
			vmBuild.Spec.Network.VPCs = append(vmBuild.Spec.Network.VPCs, v1alpha1.VPC{
				Name:     autoVPCName,
				Internet: true,
			})
			changed = true
		}
		for i := range vmBuild.Spec.Network.Subnets {
			if vmBuild.Spec.Network.Subnets[i].VPC == "" {
				vmBuild.Spec.Network.Subnets[i].VPC = autoVPCName
				changed = true
			}
		}
	}

	return changed
}

// buildingHandler drives all VMs through their per-VM lifecycle in parallel.
type buildingHandler struct {
	client     client.Client
	restConfig *rest.Config
	sshKeyPair *build.SSHKeyPair
	scheduling clone.VMScheduling
}

//nolint:gocyclo // per-VM state machine with many phase transitions
func (h *buildingHandler) Handle(ctx context.Context, vmBuild *v1alpha1.VirtualMachineBuild) (v1alpha1.BuildPhase, error) {
	logger := logf.FromContext(ctx)

	// Revalidate here as well so already-Building CRs from older controllers
	// fail with the actual manifest error rather than waiting for a timeout.
	if err := build.ValidateFiles(vmBuild); err != nil {
		return v1alpha1.BuildPhaseFailed, err
	}

	// Materialize spec.files into a ConfigMap before creating the relay pod or VMs.
	if err := build.EnsureFilesConfigMap(ctx, h.client, vmBuild); err != nil {
		return v1alpha1.BuildPhaseBuilding, fmt.Errorf("ensuring files ConfigMap: %w", err)
	}

	// Ensure floppy ConfigMaps and disk images for VMs that need them.
	// The floppy image is written to the EFI PVC, so ensure that exists first.
	floppyReady := true
	for i := range vmBuild.Spec.VMs {
		if vmBuild.Spec.VMs[i].EFIFirmware != nil {
			if err := build.EnsureEFIFirmware(ctx, h.client, vmBuild, &vmBuild.Spec.VMs[i]); err != nil {
				// A missing buildRef parent (deleted, or a stale/wrong
				// reference) can never resolve by retrying — fail fast
				// instead of spinning until Spec.Timeout, which buries the
				// real cause behind a generic timeout message. Every other
				// EnsureEFIFirmware error is a normal transient "not
				// created yet" state, so it keeps retrying as before.
				if errors.IsNotFound(err) {
					return v1alpha1.BuildPhaseFailed, fmt.Errorf("ensuring EFI firmware for VM %s: %w", vmBuild.Spec.VMs[i].Name, err)
				}
				return v1alpha1.BuildPhaseBuilding, fmt.Errorf("ensuring EFI firmware for VM %s: %w", vmBuild.Spec.VMs[i].Name, err)
			}
		}
		if vmBuild.Spec.VMs[i].Floppy != nil {
			if err := build.EnsureFloppyConfigMap(ctx, h.client, vmBuild, &vmBuild.Spec.VMs[i]); err != nil {
				return v1alpha1.BuildPhaseBuilding, fmt.Errorf("ensuring floppy ConfigMap for VM %s: %w", vmBuild.Spec.VMs[i].Name, err)
			}
			if err := build.EnsureFloppyImage(ctx, h.client, vmBuild, &vmBuild.Spec.VMs[i]); err != nil {
				return v1alpha1.BuildPhaseBuilding, fmt.Errorf("ensuring floppy image for VM %s: %w", vmBuild.Spec.VMs[i].Name, err)
			}
			ready, err := build.IsFloppyImageReady(ctx, h.client, vmBuild, &vmBuild.Spec.VMs[i])
			if err != nil {
				return v1alpha1.BuildPhaseFailed, fmt.Errorf("checking floppy image for VM %s: %w", vmBuild.Spec.VMs[i].Name, err)
			}
			if !ready {
				logger.Info("Waiting for floppy image to be built", "vm", vmBuild.Spec.VMs[i].Name)
				floppyReady = false
			}
		}
	}
	if !floppyReady {
		return v1alpha1.BuildPhaseBuilding, nil
	}

	// Always ensure the relay pod is running (all VMs use bridge NICs now).
	relayMgr := &build.RelayPodManager{Client: h.client}
	if err := relayMgr.EnsureRelayPod(ctx, vmBuild); err != nil {
		return v1alpha1.BuildPhaseBuilding, fmt.Errorf("ensuring relay pod: %w", err)
	}
	relayReady, err := relayMgr.IsRelayReady(ctx, vmBuild)
	if err != nil {
		return v1alpha1.BuildPhaseBuilding, fmt.Errorf("checking relay pod: %w", err)
	}
	if !relayReady {
		logger.Info("Waiting for relay pod to become ready")
		return v1alpha1.BuildPhaseBuilding, nil
	}

	sourceImporter := &build.SourceImporter{Client: h.client, OperatorNS: OperatorNamespace()}
	isoImporter := &build.ISOImporter{Client: h.client, OperatorNS: OperatorNamespace()}
	vmBooter := &build.VMBooter{Client: h.client, SSHPublicKey: h.sshKeyPair.PublicKeyAuthorized, Scheduling: h.scheduling}
	vmShutdown := &build.VMShutdown{Client: h.client}

	allDone := true
	for i := range vmBuild.Spec.VMs {
		vmSpec := &vmBuild.Spec.VMs[i]
		vmStatus := &vmBuild.Status.VMStatuses[i]

		if build.IsVMTerminal(vmStatus.Phase) {
			if vmStatus.Phase == v1alpha1.VMPhaseFailed {
				return v1alpha1.BuildPhaseFailed, fmt.Errorf("VM %s failed: %s", vmSpec.Name, vmStatus.Message)
			}
			continue
		}

		allDone = false
		var nextPhase v1alpha1.VMPhase
		var err error

		switch vmStatus.Phase {
		case v1alpha1.VMPhasePending:
			nextPhase = v1alpha1.VMPhaseSourceImporting

		case v1alpha1.VMPhaseSourceImporting:
			// Pre-create the boot command Job so the image is pulled during import.
			// By the time the VM boots, the pod is already running and polling VNC.
			if len(vmSpec.BootCommand) > 0 || len(vmSpec.Provisioners) > 0 {
				coordinator := &build.CoordinatorHandler{Client: h.client, RESTConfig: h.restConfig}
				if preErr := coordinator.EnsureJob(ctx, vmBuild, vmSpec, vmStatus); preErr != nil {
					logger.Error(preErr, "Failed to pre-create coordinator Job", "vm", vmSpec.Name)
				}
			}
			nextPhase, err = sourceImporter.HandleVM(ctx, vmBuild, vmSpec, vmStatus)
			if err == nil && nextPhase == v1alpha1.VMPhaseBooting && len(vmSpec.ISOs) > 0 {
				allISOsReady, isoErr := isoImporter.HandleISOs(ctx, vmBuild, vmSpec)
				if isoErr != nil {
					// isoErr already fully describes the failure (which
					// ISO, which URL) — wrapping it again here would just
					// repeat that context.
					nextPhase = v1alpha1.VMPhaseFailed
					err = isoErr
				} else if !allISOsReady {
					nextPhase = v1alpha1.VMPhaseSourceImporting
				}
			}

		case v1alpha1.VMPhaseBooting:
			nextPhase, err = vmBooter.HandleVM(ctx, vmBuild, vmSpec, vmStatus)

		case v1alpha1.VMPhaseBootCommand, v1alpha1.VMPhaseProvisioning:
			coordinator := &build.CoordinatorHandler{Client: h.client, RESTConfig: h.restConfig}
			nextPhase, err = coordinator.HandleVM(ctx, vmBuild, vmSpec, vmStatus)
			if nextPhase == v1alpha1.VMPhaseShuttingDown && !build.AllCoordinatorsComplete(ctx, h.client, vmBuild) {
				nextPhase = v1alpha1.VMPhaseProvisioning
				vmStatus.Message = "Provisioning complete, waiting for other VMs"
			}

		case v1alpha1.VMPhaseShuttingDown:
			nextPhase, err = vmShutdown.HandleVM(ctx, vmBuild, vmSpec, vmStatus)

		case v1alpha1.VMPhaseDiskCaptured:
			nextPhase = v1alpha1.VMPhaseSucceeded
		}

		if err != nil {
			logger.Error(err, "VM phase error", "vm", vmSpec.Name, "phase", vmStatus.Phase)
			if nextPhase == v1alpha1.VMPhaseFailed {
				vmStatus.Phase = v1alpha1.VMPhaseFailed
				vmStatus.Message = err.Error()
				return v1alpha1.BuildPhaseFailed, fmt.Errorf("VM %s failed: %w", vmSpec.Name, err)
			}
			continue
		}

		if nextPhase != vmStatus.Phase {
			logger.Info("VM phase transition", "vm", vmSpec.Name, "from", vmStatus.Phase, "to", nextPhase)
			vmStatus.Phase = nextPhase
		}
	}

	if allDone {
		return v1alpha1.BuildPhaseCapturingDisks, nil
	}
	return v1alpha1.BuildPhaseBuilding, nil
}

// capturingHandler drives disk capture for all VMs in parallel.
type capturingHandler struct {
	client client.Client
}

func (h *capturingHandler) Handle(ctx context.Context, vmBuild *v1alpha1.VirtualMachineBuild) (v1alpha1.BuildPhase, error) {
	logger := logf.FromContext(ctx)

	// Clean up the relay pod.
	relayMgr := &build.RelayPodManager{Client: h.client}
	_ = relayMgr.CleanupRelayPod(ctx, vmBuild)

	// Delete floppy.img from any VM's EFI PVC before templating. The efivars
	// PVC is reused verbatim by the persisted template and restored verbatim
	// into every clone, and floppy injection in the sidecar hook is gated
	// purely by that file's presence — so it must be gone before this build
	// can advance to TemplateProvisioning, or every template/clone would
	// also get a phantom floppy device. Gated the same way the Building
	// phase gates on floppyReady (see buildingHandler.Handle above).
	floppyCleaned := true
	for i := range vmBuild.Spec.VMs {
		vmSpec := &vmBuild.Spec.VMs[i]
		if vmSpec.Floppy == nil {
			continue
		}
		if err := build.EnsureFloppyCleanup(ctx, h.client, vmBuild, vmSpec); err != nil {
			return v1alpha1.BuildPhaseCapturingDisks, fmt.Errorf("ensuring floppy cleanup for VM %s: %w", vmSpec.Name, err)
		}
		ready, err := build.IsFloppyCleanupReady(ctx, h.client, vmBuild, vmSpec)
		if err != nil {
			return v1alpha1.BuildPhaseFailed, fmt.Errorf("checking floppy cleanup for VM %s: %w", vmSpec.Name, err)
		}
		if !ready {
			logger.Info("Waiting for floppy image cleanup", "vm", vmSpec.Name)
			floppyCleaned = false
		}
	}

	capturer := &build.DiskCapturer{Client: h.client}
	allCaptured := true

	for i := range vmBuild.Spec.VMs {
		vmSpec := &vmBuild.Spec.VMs[i]
		vmStatus := &vmBuild.Status.VMStatuses[i]

		if vmStatus.OutputDataVolume != "" {
			continue
		}

		allCaptured = false
		nextPhase, err := capturer.HandleVM(ctx, vmBuild, vmSpec, vmStatus)
		if err != nil {
			if nextPhase == v1alpha1.VMPhaseFailed {
				return v1alpha1.BuildPhaseFailed, fmt.Errorf("VM %s disk capture failed: %w", vmSpec.Name, err)
			}
			continue
		}

		if nextPhase == v1alpha1.VMPhaseSucceeded {
			vmStatus.Phase = v1alpha1.VMPhaseSucceeded
		}
	}

	if allCaptured && floppyCleaned {
		return v1alpha1.BuildPhaseTemplateProvisioning, nil
	}

	return v1alpha1.BuildPhaseCapturingDisks, nil
}
