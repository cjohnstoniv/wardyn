// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	networkingv1 "k8s.io/api/networking/v1"
)

// cloudMetadataAddr is the link-local instance-metadata address on every
// major cloud. SECURITY: the proxy netpol's egress carves it out so a
// compromised proxy can't reach node/instance credentials.
const cloudMetadataAddr = "169.254.169.254/32"

// azureWireServerAddr is Azure's WireServer and host agent plugin address, carved out with
// cloudMetadataAddr. It also serves Azure DNS, which the proxy reaches only through CoreDNS.
const azureWireServerAddr = "168.63.129.16/32"

// notMetadataIPBlock is 0.0.0.0/0 except the cloud-metadata addresses, shared
// by the proxy netpol's DNS and general egress rules so they can't drift
// apart. IPv4-only.
func notMetadataIPBlock() *networkingv1.IPBlock {
	return &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: []string{cloudMetadataAddr, azureWireServerAddr}}
}

// clusterDNSPeer selects the cluster DNS pods: CoreDNS in kube-system, which
// carries k8s-app=kube-dns on kind, EKS, GKE and AKS. The two labels are fixed
// here because the driver config has no DNS namespace or label setting; a
// cluster that runs DNS elsewhere is not covered by this peer. The
// kubernetes.io/metadata.name label is set automatically from Kubernetes 1.21;
// on an older cluster the peer matches nothing and the address-range peer
// still applies.
func clusterDNSPeer() networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}},
		PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}},
	}
}
