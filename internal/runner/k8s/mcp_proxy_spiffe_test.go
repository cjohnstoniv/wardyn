// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// TestMCPProxyPodAttestsForTheRunsEntry: with the SPIRE mount set, an MCP server's proxy pod runs as the proxy
// account with the Workload API socket, labelled with its run and the mcp-proxy component, which are the selectors
// of the run's second SPIRE entry; the server's own pod gets neither the account nor the socket, so only its proxy
// can attest as the run.
func TestMCPProxyPodAttestsForTheRunsEntry(t *testing.T) {
	d, _ := newTestDriver(t, Config{SPIFFE: SPIFFEMount{CSIDriver: "csi.spiffe.io", ProxyServiceAccount: "wardyn-proxy"}})
	runID := uuid.New()
	spec := mcpTestSpec(runID, 0)
	proxyPod, err := d.buildMCPProxyPod(testNamespace, spec, "https://wardyn.example:8443", nil)
	if err != nil {
		t.Fatalf("buildMCPProxyPod: %v", err)
	}
	if proxyPod.Spec.ServiceAccountName != "wardyn-proxy" || spiffeVolume(proxyPod) == nil {
		t.Fatalf("MCP proxy pod: ServiceAccountName %q, CSI volume %+v, want the proxy account and the volume",
			proxyPod.Spec.ServiceAccountName, spiffeVolume(proxyPod))
	}
	if l := proxyPod.Labels; l[labelRun] != runID.String() || l[labelComponent] != componentMCPProxy {
		t.Fatalf("MCP proxy pod labels %v, want %s=%s and %s=%s", l, labelRun, runID, labelComponent, componentMCPProxy)
	}
	server, err := d.buildMCPPod(context.Background(), testNamespace, spec, "10.96.0.9")
	if err != nil {
		t.Fatalf("buildMCPPod: %v", err)
	}
	if server.Spec.ServiceAccountName != "" || spiffeVolume(server) != nil {
		t.Errorf("MCP server pod: ServiceAccountName %q, CSI volume %+v, want neither", server.Spec.ServiceAccountName, spiffeVolume(server))
	}
}
