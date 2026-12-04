// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"crypto/fips140"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/auditsign"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/hoptls"
	"github.com/cjohnstoniv/wardyn/internal/pqposture"
)

// mountPostQuantumRoutes registers GET /post-quantum/posture. Called with securityOps: the security tier is
// accountable for egress.tls.post_quantum and the SSH mode, so it is the tier that reads where they stand,
// like the egress baseline it sits beside.
func (s *Server) mountPostQuantumRoutes(securityOps chi.Router) {
	securityOps.Get("/post-quantum/posture", s.handlePostQuantumPosture)
}

// handlePostQuantumPosture (securityOps) lists every Wardyn link with its configured policy, how its key
// exchange is observed and what authenticates it (pqposture.Links, the one place those facts live), and the
// group this replica saw on the connection that reached it (the client's own, or an ingress's hop: it cannot tell). It probes nothing and changes nothing.
func (s *Server) handlePostQuantumPosture(w http.ResponseWriter, r *http.Request) {
	egressRequire := false
	if s.cfg.Store != nil {
		sc, err := s.cfg.Store.GetSiteConfig(r.Context())
		if err != nil {
			writeServerError(w, r, "get site config", err)
			return
		}
		egressRequire = sc.EgressPostQuantum() == proxy.PostQuantumRequire
	}
	groups := hoptls.HybridGroups()
	names := make([]string, len(groups))
	for i, g := range groups {
		names[i] = hoptls.GroupName(g)
	}
	req := pqposture.Request{TLS: r.TLS != nil}
	if r.TLS != nil && r.TLS.CurveID != 0 {
		req.Group = hoptls.GroupName(r.TLS.CurveID)
	}
	links := pqposture.Links(pqposture.Deployment{
		HybridGroups: names, EgressRequire: egressRequire, SSHMode: s.cfg.SSHPostQuantum,
		SSHEnabled:   s.cfg.SSHListenAddr != "" && len(s.cfg.SSHHostKey) > 0,
		FIPSEnforced: fips140.Enforced(), AuditHybridCapable: auditsign.HybridCapable(), Request: req,
	})
	writeJSON(w, http.StatusOK, pqposture.NewPosture(links, req))
}
