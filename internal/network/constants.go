// SPDX-License-Identifier: GPL-3.0-only

package network

const (
	// Unstructured object field names.
	fieldAPIVersion = "apiVersion"
	fieldKind       = "kind"
	fieldLabels     = "labels"
	fieldMetadata   = "metadata"
	fieldName       = "name"
	fieldSpec       = "spec"

	// Kubernetes kinds.
	kindSubnet = "Subnet"
	kindVpc    = "Vpc"

	// API groups.
	groupKubeOVN = "kubeovn.io"

	// API versions.
	apiVersionKubeOVN = "kubeovn.io/v1"

	// Shared string values.
	defaultRouteCIDR = "0.0.0.0/0"
)
