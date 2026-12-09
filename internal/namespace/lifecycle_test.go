// SPDX-License-Identifier: GPL-3.0-only

package namespace

import (
	"regexp"
	"testing"
)

// cloneIDPattern must equal the spec.cloneID pattern in the VirtualMachineClone
// CRD, so generated and supplied clone IDs have the same format.
var cloneIDPattern = regexp.MustCompile(`^ns-[a-z][0-9a-z]{14}$`)

func TestGenerateNamespaceName_MatchesCloneIDPattern(t *testing.T) {
	for range 1000 {
		if id := GenerateNamespaceName("ns-"); !cloneIDPattern.MatchString(id) {
			t.Fatalf("generated ID %q does not match %s", id, cloneIDPattern)
		}
	}
}
