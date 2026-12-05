// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// The runs namespace is never created by the chart (values.yaml k8s.runsNamespace), so its Pod Security level is the
// platform team's. Wardyn's pods meet `restricted` (baseSecurityContext), and the proxy pod's one sysctl
// (net.ipv4.ip_unprivileged_port_start, proxyDNSSysctls) is on the allowed list of baseline and restricted at every
// version (Pod Security's sysctlsAllowedV1Dot0). The setup status names the labels it finds; reading them needs `get` on the namespace, which the chart
// grants only under k8s.readNamespaceLabels (WARDYN_K8S_READ_NAMESPACE_LABELS), so a denied read is "unreadable",
// never a failure.

const (
	labelPSSEnforce        = "pod-security.kubernetes.io/enforce"
	labelPSSEnforceVersion = "pod-security.kubernetes.io/enforce-version"
	// podSecurityTTL is how long a read stands: the setup status asks on every load.
	podSecurityTTL     = 5 * time.Minute
	podSecurityTimeout = 5 * time.Second
)

// podSecurityCache is the last read of every runs namespace's labels.
type podSecurityCache struct {
	mu   sync.Mutex
	at   time.Time
	read []runner.NamespacePodSecurity
}

// podSecurity reads each runs namespace's Pod Security labels, from the cache while it is fresh. With the read switched
// off it is nil: the setup status then says it did not look.
func (d *Driver) podSecurity(ctx context.Context) []runner.NamespacePodSecurity {
	if !d.cfg.ReadNamespaceLabels {
		return nil
	}
	d.pss.mu.Lock()
	defer d.pss.mu.Unlock()
	if d.pss.read != nil && d.now().Sub(d.pss.at) < podSecurityTTL {
		return d.pss.read
	}
	out := make([]runner.NamespacePodSecurity, 0, len(d.cfg.Namespaces))
	for _, ns := range d.cfg.Namespaces {
		rctx, cancel := context.WithTimeout(ctx, podSecurityTimeout)
		obj, err := d.clientset.CoreV1().Namespaces().Get(rctx, ns, metav1.GetOptions{})
		cancel()
		if err != nil {
			out = append(out, runner.NamespacePodSecurity{Namespace: ns})
			continue
		}
		out = append(out, runner.NamespacePodSecurity{Namespace: ns, Readable: true,
			Enforce: obj.Labels[labelPSSEnforce], EnforceVersion: obj.Labels[labelPSSEnforceVersion]})
	}
	d.pss.read, d.pss.at = out, d.now()
	return out
}

// hardening is this substrate's part of the setup status: the namespaces' Pod Security labels and whether user
// namespaces are asked for and qualified on every runs namespace.
func (d *Driver) hardening(ctx context.Context) runner.PodHardening {
	h := runner.PodHardening{PodSecurity: d.podSecurity(ctx), K8sUserNS: "off"}
	if d.cfg.UserNamespaces {
		h.K8sUserNS = "qualified" // boot refuses otherwise (bootUserNS), so a live driver has every namespace's verdict
	}
	return h
}
