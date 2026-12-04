// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// K-3 PSS: setup status names the level of the runs namespace the chart never labels.
func TestPodSecurityRow(t *testing.T) {
	read := func(enforce, version string) []runner.NamespacePodSecurity {
		return []runner.NamespacePodSecurity{{Namespace: "wardyn-runs", Readable: true, Enforce: enforce, EnforceVersion: version}}
	}
	for _, tc := range []struct {
		name   string
		nss    []runner.NamespacePodSecurity
		status string
		detail string
	}{
		{"not read", nil, "info", "did not read"},
		{"unreadable", []runner.NamespacePodSecurity{{Namespace: "wardyn-runs"}}, "info", "could not be read"},
		{"unlabelled", read("", ""), "warn", "no pod-security.kubernetes.io/enforce label"},
		{"privileged", read("privileged", ""), "warn", "admits any pod"},
		{"restricted latest", read("restricted", ""), "ok", "enforce=restricted (latest)"},
		{"baseline pinned v1.30", read("baseline", "v1.30"), "ok", "at v1.30"},
		{"restricted latest pin", read("restricted", "latest"), "ok", "at latest"},
		{"restricted pinned before the sysctl", read("restricted", "v1.26"), "warn", "ip_unprivileged_port_start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := podSecurityRow(tc.nss)
			if row.ID != "k8s_pod_security" || row.Status != tc.status || !strings.Contains(row.Detail, tc.detail) || row.Blocking {
				t.Fatalf("row = %+v, want status %s containing %q, never blocking", row, tc.status, tc.detail)
			}
			if (row.Status != "ok") != (row.Fix != "") {
				t.Errorf("fix = %q for status %s", row.Fix, row.Status)
			}
		})
	}
}

func TestPodHardeningRows(t *testing.T) {
	ids := func(h runner.PodHardening) string {
		var out []string
		for _, r := range podHardeningRows(h) {
			out = append(out, r.ID+":"+r.Status)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct {
		name string
		h    runner.PodHardening
		want string
	}{
		{"no substrate hardening", runner.PodHardening{}, ""},
		{"k8s, userns off", runner.PodHardening{K8sUserNS: "off"}, "k8s_pod_security:info"},
		{"k8s, userns qualified", runner.PodHardening{K8sUserNS: "qualified"}, "k8s_pod_security:info,k8s_user_namespaces:ok"},
		{"docker remap", runner.PodHardening{DockerUserNS: "remap"}, "docker_userns_remap:info"},
		{"docker plain", runner.PodHardening{DockerUserNS: "none"}, "docker_userns_remap:info"},
	} {
		if got := ids(tc.h); got != tc.want {
			t.Errorf("%s: rows = %q, want %q", tc.name, got, tc.want)
		}
	}
	if d := podHardeningRows(runner.PodHardening{DockerUserNS: "remap"})[0].Detail; !strings.Contains(d, "userns-remap") {
		t.Errorf("remap detail = %q", d)
	}
}
