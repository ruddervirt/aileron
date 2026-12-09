// SPDX-License-Identifier: GPL-3.0-only

package build

import (
	"context"
	"testing"
	"time"

	v1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestParseNamespacedName(t *testing.T) {
	tests := []struct {
		input   string
		wantNS  string
		wantN   string
		wantErr bool
	}{
		{"images/my-dv", "images", "my-dv", false},
		{"default/output-vol", testDefaultName, "output-vol", false},
		{"no-slash", "", "", true},
		{"a/b/c", "a", "b/c", false}, // first slash wins
	}

	for _, tt := range tests {
		ns, name, err := parseNamespacedName(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("parseNamespacedName(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			continue
		}
		if err != nil {
			continue
		}
		if ns != tt.wantNS || name != tt.wantN {
			t.Errorf("parseNamespacedName(%q) = (%q, %q), want (%q, %q)", tt.input, ns, name, tt.wantNS, tt.wantN)
		}
	}
}

// sourceCacheDV builds a source-cache DataVolume in the given import
// state, mirroring iso_test.go's cacheDV for SourceImporter.ensureCacheDV's
// twin cache-import code path. transitioned sets the Running condition's
// lastTransitionTime — cacheImportError's grace period keys off that, not
// the DataVolume's creation time.
func sourceCacheDV(name string, transitioned time.Time, phase string, runningCond []string) *unstructured.Unstructured {
	dv := &unstructured.Unstructured{}
	dv.SetGroupVersionKind(dvGVK)
	dv.SetName(name)
	dv.SetNamespace("op-ns")
	status := map[string]any{fieldPhase: phase}
	if runningCond != nil {
		status[fieldConditions] = []any{
			map[string]any{
				fieldType: dvConditionRunning, fieldStatus: runningCond[0], fieldReason: runningCond[1],
				fieldMessage: "connection refused", "lastTransitionTime": transitioned.UTC().Format(time.RFC3339),
			},
		}
	}
	dv.Object[fieldStatus] = status
	return dv
}

// TestSourceImporter_EnsureCacheDV_FailsFastOnStalledImport is the
// SourceImporter twin of iso_test.go's ISO regression test: a cached
// source DataVolume (URL/containerDisk import) whose importer pod is
// crashlooping without CDI ever setting status.phase to Failed must fail
// fast past the grace period instead of polling forever.
func TestSourceImporter_EnsureCacheDV_FailsFastOnStalledImport(t *testing.T) {
	old := time.Now().Add(-10 * time.Minute)
	dv := sourceCacheDV("src-deadurl", old, "ImportInProgress", []string{conditionStatusFalse, dvReasonError})

	cl := fake.NewClientBuilder().WithScheme(isoScheme(t)).WithObjects(dv).Build()
	s := &SourceImporter{Client: cl, OperatorNS: testOperatorNS}

	_, err := s.ensureCacheDV(context.Background(), &v1alpha1.BuildVM{}, &resolvedSource{}, "src-deadurl", "op-ns")
	if err == nil {
		t.Fatal("ensureCacheDV: want error for a stalled import past the grace period, got nil")
	}
}

// TestSourceImporter_EnsureCacheDV_StillWaitingWithinGracePeriod guards
// the grace period: a freshly-created cache DV that's already stalled
// must not fail immediately.
func TestSourceImporter_EnsureCacheDV_StillWaitingWithinGracePeriod(t *testing.T) {
	fresh := time.Now()
	dv := sourceCacheDV("src-fresh", fresh, "ImportInProgress", []string{conditionStatusFalse, dvReasonError})

	cl := fake.NewClientBuilder().WithScheme(isoScheme(t)).WithObjects(dv).Build()
	s := &SourceImporter{Client: cl, OperatorNS: testOperatorNS}

	ready, err := s.ensureCacheDV(context.Background(), &v1alpha1.BuildVM{}, &resolvedSource{}, "src-fresh", "op-ns")
	if err != nil {
		t.Fatalf("ensureCacheDV: want nil error within the grace period, got %v", err)
	}
	if ready {
		t.Error("ensureCacheDV: ready = true, want false (still importing)")
	}
}

// sourceCacheCleanupDV builds a ruddervirt.io/source-cache DataVolume with a
// last-used annotation, mirroring iso_test.go's cacheDV for
// CleanupExpiredSourceCaches.
func sourceCacheCleanupDV(name string, lastUsed time.Time, phase string, runningCond []string) *unstructured.Unstructured {
	dv := &unstructured.Unstructured{}
	dv.SetGroupVersionKind(dvGVK)
	dv.SetName(name)
	dv.SetNamespace("op-ns")
	dv.SetLabels(map[string]string{"ruddervirt.io/source-cache": valueTrue})
	dv.SetAnnotations(map[string]string{
		"ruddervirt.io/source-last-used": lastUsed.UTC().Format(time.RFC3339),
	})
	status := map[string]any{fieldPhase: phase}
	if runningCond != nil {
		status[fieldConditions] = []any{
			map[string]any{fieldType: dvConditionRunning, fieldStatus: runningCond[0], fieldReason: runningCond[1]},
		}
	}
	dv.Object[fieldStatus] = status
	return dv
}

// TestCleanupExpiredSourceCaches is the SourceImporter twin of
// iso_test.go's TestCleanupExpiredISOs: a boot-disk source cache DV whose
// dead source URL keeps CDI crashlooping the importer-prime pod forever
// (never Succeeded, never Failed) must still get reaped once stalled past
// the TTL — see CleanupExpiredSourceCaches.
func TestCleanupExpiredSourceCaches(t *testing.T) {
	expired := time.Now().Add(-48 * time.Hour)
	fresh := time.Now().Add(-1 * time.Hour)

	tests := []struct {
		name    string
		dv      *unstructured.Unstructured
		deleted bool
	}{
		{
			name:    "expired succeeded import → reaped",
			dv:      sourceCacheCleanupDV("src-a", expired, PhaseSucceeded, nil),
			deleted: true,
		},
		{
			name:    "expired failed import → reaped",
			dv:      sourceCacheCleanupDV("src-b", expired, PhaseFailed, nil),
			deleted: true,
		},
		{
			name:    "expired stalled import (Running=False/Error) → reaped",
			dv:      sourceCacheCleanupDV("src-c", expired, "ImportInProgress", []string{conditionStatusFalse, dvReasonError}),
			deleted: true,
		},
		{
			name:    "expired but actively downloading (Running=True) → kept",
			dv:      sourceCacheCleanupDV("src-d", expired, "ImportInProgress", []string{conditionStatusTrue, testPodRunningMsg}),
			deleted: false,
		},
		{
			name:    "fresh stalled import → kept until TTL",
			dv:      sourceCacheCleanupDV("src-e", fresh, "ImportInProgress", []string{conditionStatusFalse, dvReasonError}),
			deleted: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(isoScheme(t)).WithObjects(tc.dv).Build()
			s := &SourceImporter{Client: cl, OperatorNS: testOperatorNS}

			if err := s.CleanupExpiredSourceCaches(context.Background(), "op-ns", 24*time.Hour); err != nil {
				t.Fatalf("CleanupExpiredSourceCaches: %v", err)
			}

			got := &unstructured.Unstructured{}
			got.SetGroupVersionKind(dvGVK)
			err := cl.Get(context.Background(), types.NamespacedName{Name: tc.dv.GetName(), Namespace: testOperatorNS}, got)
			gone := err != nil
			if gone != tc.deleted {
				t.Errorf("DV deleted = %v, want %v (get err: %v)", gone, tc.deleted, err)
			}
		})
	}
}
