// SPDX-License-Identifier: GPL-3.0-only

package kubevirt

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// KSMConfig is the operator's KSM (kernel same-page merging) setting for the
// KubeVirt CR. KSM dedupes identical memory pages across VMs on a node, which
// suits many clones of the same template. See docs/scaling.md for the CPU cost
// and the cross-VM side channel.
type KSMConfig struct {
	Enabled bool
	// NodeLabelSelector is the JSON label selector for the nodes that run KSM.
	// "{}" (or empty) selects every node.
	NodeLabelSelector string
}

// ksmPatch returns the merge patch that enables KSM on kv, or nil when no
// patch is needed: KSM is disabled in the operator config, or the KubeVirt CR
// already has a ksmConfiguration.nodeLabelSelector. An existing selector is
// never changed, so an environment owner's own choice wins.
func ksmPatch(kv *unstructured.Unstructured, cfg KSMConfig) (map[string]any, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(kv.Object,
		fieldSpec, fieldConfiguration, "ksmConfiguration", "nodeLabelSelector"); found {
		return nil, nil
	}
	selector := map[string]any{}
	if cfg.NodeLabelSelector != "" {
		if err := json.Unmarshal([]byte(cfg.NodeLabelSelector), &selector); err != nil {
			return nil, fmt.Errorf("parsing KSM node label selector %q: %w", cfg.NodeLabelSelector, err)
		}
		if selector == nil {
			selector = map[string]any{}
		}
	}
	return map[string]any{
		fieldSpec: map[string]any{
			fieldConfiguration: map[string]any{
				"ksmConfiguration": map[string]any{
					"nodeLabelSelector": selector,
				},
			},
		},
	}, nil
}

// EnsureKSM sets spec.configuration.ksmConfiguration.nodeLabelSelector on the
// KubeVirt CR when KSM is enabled and the field is absent. It never removes or
// changes an existing configuration.
func EnsureKSM(ctx context.Context, cfg *rest.Config, ksm KSMConfig) error {
	logger := log.FromContext(ctx).WithName("kubevirt-ksm")
	if !ksm.Enabled {
		logger.Info("KSM management disabled; leaving the KubeVirt CR as it is")
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("creating dynamic client: %w", err)
	}
	list, err := client.Resource(kubevirtGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing KubeVirt CRs: %w", err)
	}
	if len(list.Items) == 0 {
		return fmt.Errorf("no KubeVirt CR found in cluster")
	}
	kv := &list.Items[0]

	patch, err := ksmPatch(kv, ksm)
	if err != nil {
		return err
	}
	if patch == nil {
		logger.Info("KubeVirt KSM configuration already set")
		return nil
	}

	patchData, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("marshaling patch: %w", err)
	}
	_, err = client.Resource(kubevirtGVR).Namespace(kv.GetNamespace()).Patch(
		ctx, kv.GetName(), types.MergePatchType, patchData, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patching KubeVirt CR: %w", err)
	}
	logger.Info("KubeVirt KSM enabled", "nodeLabelSelector", ksm.NodeLabelSelector)
	return nil
}
