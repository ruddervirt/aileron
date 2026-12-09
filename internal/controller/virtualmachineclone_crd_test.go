// SPDX-License-Identifier: GPL-3.0-only

package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	aileroniov1alpha1 "github.com/ruddervirt/aileron/api/v1alpha1"
)

// These run against the envtest API server, which enforces the generated CRD
// schema: the spec.cloneID pattern and the immutability rule.
var _ = Describe("VirtualMachineClone spec.cloneID validation", func() {
	newClone := func(cloneID string) *aileroniov1alpha1.VirtualMachineClone {
		return &aileroniov1alpha1.VirtualMachineClone{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "cloneid-", Namespace: testDefaultName},
			Spec:       aileroniov1alpha1.VirtualMachineCloneSpec{TemplateName: "tpl", CloneID: cloneID},
		}
	}

	DescribeTable("rejects a malformed cloneID",
		func(cloneID string) {
			err := k8sClient.Create(context.Background(), newClone(cloneID))
			Expect(errors.IsInvalid(err)).To(BeTrue(), "got %v", err)
		},
		Entry("32 hex characters", "ns-0123456789abcdef0123456789abcdef"),
		Entry("starts with a digit", "ns-1k8a3f9bx2c1mp4"),
	)

	It("accepts a CUID2 cloneID and refuses to change it", func() {
		ctx := context.Background()
		vmc := newClone("ns-k8a3f9bx2c1mp4q")
		Expect(k8sClient.Create(ctx, vmc)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, vmc) })

		vmc.Spec.CloneID = "ns-j7d2e5hn9w3yk8r"
		err := k8sClient.Update(ctx, vmc)
		Expect(errors.IsInvalid(err)).To(BeTrue(), "got %v", err)
		Expect(err.Error()).To(ContainSubstring("cloneID is immutable"))
	})
})
