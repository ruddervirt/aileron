// SPDX-License-Identifier: GPL-3.0-only

package kubevirt

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func kubevirtCR(ksm map[string]any) *unstructured.Unstructured {
	configuration := map[string]any{}
	if ksm != nil {
		configuration["ksmConfiguration"] = ksm
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"configuration": configuration},
	}}
}

func patchSelector(t *testing.T, patch map[string]any) any {
	t.Helper()
	v, found, err := unstructured.NestedFieldNoCopy(patch,
		"spec", "configuration", "ksmConfiguration", "nodeLabelSelector")
	if err != nil || !found {
		t.Fatalf("patch has no nodeLabelSelector: %v", patch)
	}
	return v
}

func TestKSMPatch_SetsAllNodesSelectorWhenAbsent(t *testing.T) {
	for _, sel := range []string{"", "{}"} {
		patch, err := ksmPatch(kubevirtCR(nil), KSMConfig{Enabled: true, NodeLabelSelector: sel})
		if err != nil {
			t.Fatal(err)
		}
		if got := patchSelector(t, patch); !reflect.DeepEqual(got, map[string]any{}) {
			t.Errorf("selector %q: nodeLabelSelector = %v, want {}", sel, got)
		}
	}
}

func TestKSMPatch_UsesConfiguredSelector(t *testing.T) {
	patch, err := ksmPatch(kubevirtCR(nil), KSMConfig{
		Enabled:           true,
		NodeLabelSelector: `{"matchLabels":{"ksm":"on"}}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"matchLabels": map[string]any{"ksm": "on"}}
	if got := patchSelector(t, patch); !reflect.DeepEqual(got, want) {
		t.Errorf("nodeLabelSelector = %v, want %v", got, want)
	}
}

func TestKSMPatch_LeavesExistingSelector(t *testing.T) {
	kv := kubevirtCR(map[string]any{"nodeLabelSelector": map[string]any{
		"matchLabels": map[string]any{"owner": "choice"},
	}})
	patch, err := ksmPatch(kv, KSMConfig{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if patch != nil {
		t.Errorf("patch = %v, want nil for an existing selector", patch)
	}
}

func TestKSMPatch_DisabledDoesNothing(t *testing.T) {
	patch, err := ksmPatch(kubevirtCR(nil), KSMConfig{Enabled: false, NodeLabelSelector: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	if patch != nil {
		t.Errorf("patch = %v, want nil when disabled", patch)
	}
}

func TestKSMPatch_InvalidSelector(t *testing.T) {
	if _, err := ksmPatch(kubevirtCR(nil), KSMConfig{Enabled: true, NodeLabelSelector: "not json"}); err == nil {
		t.Error("expected an error for an invalid selector")
	}
}
