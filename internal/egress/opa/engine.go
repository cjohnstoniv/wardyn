// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package opa is the embedded OPA engine behind egress.Evaluator: a Rego bundle compiled into the proxy
// process, evaluated in process, with no server and no network. It decides a host's verdict and whether a
// method passes, nothing else. The proxy's adapter (internal/egress/proxy, opaEvaluator) puts the live
// deny list in front of it and keeps the port rule, host rules and every other policy read builtin.
package opa

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/rego"
	"github.com/open-policy-agent/opa/v1/storage/inmem"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/domainmatch"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

//go:embed egress.rego
var defaultModule string

// ErrUndefined is the error of an evaluation that gave no answer: the proxy denies it, like any other error.
var ErrUndefined = errors.New("opa: the policy gave no verdict")

const (
	queryVerdict = "data.wardyn.egress.verdict"
	queryMethod  = "data.wardyn.egress.method_allowed"
	queryVersion = "data.wardyn.egress.bundle_version"
)

// Query is the host and port one request asks about, as the proxy canonicalises them. AltHost is the address
// a non-standard IP spelling names, "" otherwise; the bundle reads it for denies only.
type Query struct {
	Host    string
	AltHost string
	Port    int
}

// Engine is a Rego bundle prepared once over one run's policy. It is immutable: the bundle and the policy it
// reads are fixed when the proxy starts, and a running proxy takes only the deny-only live list, which the
// proxy's adapter checks before it asks the engine.
type Engine struct {
	verdict rego.PreparedEvalQuery
	method  rego.PreparedEvalQuery
	version string
}

// New prepares the bundle compiled into this binary over spec.
func New(spec types.RunPolicySpec) (*Engine, error) { return NewWithModule(spec, defaultModule) }

// NewWithModule prepares module, a Rego module in package wardyn.egress, over spec. The proxy takes only the
// embedded bundle; this is how a test supplies a bundle that is undefined or fails.
func NewWithModule(spec types.RunPolicySpec, module string) (*Engine, error) {
	data, err := json.Marshal(map[string]any{"spec": specData(spec)})
	if err != nil {
		return nil, fmt.Errorf("opa: encode policy: %w", err)
	}
	opts := []func(*rego.Rego){
		rego.Module("egress.rego", module),
		rego.Store(inmem.NewFromReader(strings.NewReader(string(data)))),
		rego.Capabilities(offlineCapabilities()),
		rego.StrictBuiltinErrors(true),
	}
	prepare := func(q string) (rego.PreparedEvalQuery, error) {
		pq, err := rego.New(append([]func(*rego.Rego){rego.Query(q)}, opts...)...).PrepareForEval(context.Background())
		if err != nil {
			return pq, fmt.Errorf("opa: compile bundle: %w", err)
		}
		return pq, nil
	}
	e := &Engine{}
	if e.verdict, err = prepare(queryVerdict); err != nil {
		return nil, err
	}
	if e.method, err = prepare(queryMethod); err != nil {
		return nil, err
	}
	if e.version, err = bundleVersion(prepare, module); err != nil {
		return nil, err
	}
	return e, nil
}

// bundleVersion reads the bundle's own bundle_version and adds a digest of the module's bytes.
func bundleVersion(prepare func(string) (rego.PreparedEvalQuery, error), module string) (string, error) {
	pq, err := prepare(queryVersion)
	if err != nil {
		return "", err
	}
	v, err := evalString(context.Background(), pq, nil)
	if err != nil || v == "" {
		return "", fmt.Errorf("opa: the bundle has no bundle_version (%v)", err)
	}
	sum := sha256.Sum256([]byte(module))
	return v + "+" + hex.EncodeToString(sum[:])[:12], nil
}

// Version names the bundle this engine runs: its bundle_version and a digest of its bytes.
func (e *Engine) Version() string { return e.version }

// Verdict is the bundle's host verdict. An evaluation that fails, is cancelled, gives no answer or gives
// anything but allow, deny or unknown returns an error, which the proxy treats as a deny.
func (e *Engine) Verdict(ctx context.Context, q Query) (egress.HostVerdict, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	v, err := evalString(ctx, e.verdict, map[string]any{"host": q.Host, "alt_host": q.AltHost, "port": q.Port})
	if err != nil {
		return "", err
	}
	switch hv := egress.HostVerdict(v); hv {
	case egress.VerdictAllow, egress.VerdictDeny, egress.VerdictUnknown:
		return hv, nil
	}
	return "", fmt.Errorf("opa: unrecognised verdict %q", v)
}

// MethodAllowed reports whether the bundle lets method pass. Anything but a clear true is false.
func (e *Engine) MethodAllowed(method string) bool {
	rs, err := e.method.Eval(context.Background(), rego.EvalInput(map[string]any{"method": method}))
	if err != nil || len(rs) != 1 || len(rs[0].Expressions) != 1 {
		return false
	}
	ok, _ := rs[0].Expressions[0].Value.(bool)
	return ok
}

func evalString(ctx context.Context, pq rego.PreparedEvalQuery, input map[string]any) (string, error) {
	rs, err := pq.Eval(ctx, rego.EvalInput(input))
	if err != nil {
		return "", err
	}
	if len(rs) != 1 || len(rs[0].Expressions) != 1 {
		return "", ErrUndefined
	}
	s, ok := rs[0].Expressions[0].Value.(string)
	if !ok {
		return "", fmt.Errorf("opa: the answer is %T, want a string", rs[0].Expressions[0].Value)
	}
	return s, nil
}

// offlineCapabilities is this OPA's builtin set without the ones that reach outside the process.
func offlineCapabilities() *ast.Capabilities {
	caps := ast.CapabilitiesForThisVersion()
	caps.Builtins = slices.DeleteFunc(caps.Builtins, func(b *ast.Builtin) bool {
		return b.Name == "http.send" || strings.HasPrefix(b.Name, "net.lookup_") || b.Name == "opa.runtime"
	})
	caps.AllowNet = []string{}
	return caps
}

type wildPort struct {
	Suffix string `json:"suffix"`
	Port   int    `json:"port"`
}

// splitEntries reads list entries with domainmatch.Classify, so an entry means here what it means to the
// builtin evaluator. Every list is non-nil: the bundle reads each one.
func splitEntries(entries []string) (exact, exactPort, wild []string, wildPorts []wildPort) {
	exact, exactPort, wild, wildPorts = []string{}, []string{}, []string{}, []wildPort{}
	for _, d := range entries {
		e, w, port := domainmatch.Classify(d)
		switch {
		case w != "" && port > 0:
			wildPorts = append(wildPorts, wildPort{w, port})
		case w != "":
			wild = append(wild, w)
		case e != "" && port > 0:
			exactPort = append(exactPort, fmt.Sprintf("%s:%d", e, port))
		case e != "":
			exact = append(exact, e)
		}
	}
	return exact, exactPort, wild, wildPorts
}

// specData is the run's host lists and method restriction as the bundle reads them (data.spec).
func specData(spec types.RunPolicySpec) map[string]any {
	methods := []string{}
	for _, m := range spec.AllowedMethods {
		if m = strings.ToUpper(strings.TrimSpace(m)); m != "" {
			methods = append(methods, m)
		}
	}
	ae, aep, aw, awp := splitEntries(spec.AllowedDomains)
	de, dep, dw, dwp := splitEntries(spec.DeniedDomains)
	return map[string]any{
		"allowed_exact": ae, "allowed_exact_port": aep, "allowed_wild": aw, "allowed_wild_port": awp,
		"denied_exact": de, "denied_exact_port": dep, "denied_wild": dw, "denied_wild_port": dwp,
		"allow_all": spec.AllowAllEgress, "allowed_methods": methods,
	}
}
