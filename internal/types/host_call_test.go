// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestHostCallKeyNamesHostMethodAndPath(t *testing.T) {
	base := HostCallKey("api.example.com", "GET", "/public")
	if base != HostCallKey("api.example.com", "GET", "/public") {
		t.Fatal("the key is not stable")
	}
	for _, other := range []string{
		HostCallKey("api.example.org", "GET", "/public"),
		HostCallKey("api.example.com", "POST", "/public"),
		HostCallKey("api.example.com", "GET", "/public/x"),
		// Length prefixes keep a part from sliding into the next.
		HostCallKey("api.example.comG", "ET", "/public"),
	} {
		if other == base {
			t.Fatalf("a different call has the same key %s", base)
		}
	}
}

func TestHostCallScopeValidate(t *testing.T) {
	good := HostCallScope{Host: "api.example.com", Method: "POST", Path: "/admin/users", HoldSeconds: 90}
	good.CallSHA256 = good.ComputeKey()
	if err := good.Validate(); err != nil {
		t.Fatalf("good scope: %v", err)
	}
	for name, mut := range map[string]func(*HostCallScope){
		"no host":          func(s *HostCallScope) { s.Host = "" },
		"upper host":       func(s *HostCallScope) { s.Host = "API.example.com" },
		"host with port":   func(s *HostCallScope) { s.Host = "api.example.com:443" },
		"no method":        func(s *HostCallScope) { s.Method = "" },
		"lower method":     func(s *HostCallScope) { s.Method = "post" },
		"method not token": func(s *HostCallScope) { s.Method = "PO ST" },
		"no path":          func(s *HostCallScope) { s.Path = "" },
		"query in path":    func(s *HostCallScope) { s.Path = "/admin?x=1" },
		"dot segment":      func(s *HostCallScope) { s.Path = "/a/../admin" },
		"double slash":     func(s *HostCallScope) { s.Path = "//admin" },
		"encoded slash":    func(s *HostCallScope) { s.Path = "/a%2Fb" },
		"undecoded A":      func(s *HostCallScope) { s.Path = "/%41dmin" },
		"negative hold":    func(s *HostCallScope) { s.HoldSeconds = -1 },
	} {
		s := good
		mut(&s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s: Validate passed %+v", name, s)
		}
	}
}

func TestHostCallScopeIsItsOwnKind(t *testing.T) {
	s := HostCallScope{Host: "api.example.com", Method: "GET", Path: "/", HoldSeconds: 90}
	s.CallSHA256 = s.ComputeKey()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if !IsHostCallScope(raw) || IsMCPCallScope(raw) || IsKubeCallScope(raw) {
		t.Fatalf("host scope: host %v mcp %v kube %v", IsHostCallScope(raw), IsMCPCallScope(raw), IsKubeCallScope(raw))
	}
	for _, in := range []string{
		`{"host":"api.example.com"}`, // an egress_domain scope
		`{"host":"api.example.com","call_sha256":""}`,
		`{"call_sha256":"ab","tool":"t","mcp_server":"s"}`,
		`{"call_sha256":"ab","cluster":"k8s.example.com","host":"api.example.com"}`,
		`[]`,
	} {
		if IsHostCallScope(json.RawMessage(in)) {
			t.Errorf("IsHostCallScope(%s) = true", in)
		}
	}
}

// TestHostCallHoldRuleValidates: effect hold is a rule a policy may carry.
func TestHostCallHoldRuleValidates(t *testing.T) {
	sets := []HostRuleSet{{Rules: []HostRule{{Host: "api.example.com", Methods: []string{"POST"}, Paths: []string{"/admin"}, Effect: HostRuleHold}}}}
	if err := ValidateHostRuleSets(sets); err != nil {
		t.Fatalf("a hold rule was refused: %v", err)
	}
}

// hostExactGood is a valid exact scope: no query, a JSON body of 7 bytes and its Content-Type.
func hostExactGood() HostCallScope {
	sum := func(b string) string { h := sha256.Sum256([]byte(b)); return hex.EncodeToString(h[:]) }
	s := HostCallScope{Host: "api.example.com", Method: "POST", Path: "/admin", HoldSeconds: 90, Exact: &HostExactCall{
		Scheme: "https", Port: 443, Instance: strings.Repeat("ab", 16),
		QuerySHA256: sum(""), QueryBytes: 0,
		MediaType: "application/json", ContentTypeSHA256: sum("application/json; charset=utf-8"), ContentTypeBytes: 31,
		ContentEncoding: "", BodySHA256: sum(`{"a":1}`), BodyBytes: 7}}
	s.CallSHA256 = s.ComputeKey()
	return s
}

// TestHostExactScopeValidate: Q6's field rules, one value that breaks each.
func TestHostExactScopeValidate(t *testing.T) {
	if err := hostExactGood().Validate(); err != nil {
		t.Fatalf("a valid exact scope was refused: %v", err)
	}
	empty := sha256.Sum256(nil)
	emptyHex := hex.EncodeToString(empty[:])
	for name, tc := range map[string]struct {
		mut  func(*HostExactCall)
		want string
	}{
		"scheme ftp":              {func(e *HostExactCall) { e.Scheme = "ftp" }, "exact.scheme"},
		"scheme upper":            {func(e *HostExactCall) { e.Scheme = "HTTPS" }, "exact.scheme"},
		"port 0":                  {func(e *HostExactCall) { e.Port = 0 }, "exact.port"},
		"port 65536":              {func(e *HostExactCall) { e.Port = 65536 }, "exact.port"},
		"instance short":          {func(e *HostExactCall) { e.Instance = "ab" }, "exact.instance"},
		"instance upper":          {func(e *HostExactCall) { e.Instance = strings.Repeat("AB", 16) }, "exact.instance"},
		"instance not hex":        {func(e *HostExactCall) { e.Instance = strings.Repeat("zz", 16) }, "exact.instance"},
		"query hash short":        {func(e *HostExactCall) { e.QuerySHA256 = "00" }, "exact.query_sha256"},
		"body hash upper":         {func(e *HostExactCall) { e.BodySHA256 = strings.ToUpper(e.BodySHA256) }, "exact.body_sha256"},
		"body over 1 MiB":         {func(e *HostExactCall) { e.BodyBytes = MaxHostExactBytes + 1 }, "exact.body_bytes"},
		"query negative":          {func(e *HostExactCall) { e.QueryBytes = -1 }, "exact.query_bytes"},
		"zero body, other hash":   {func(e *HostExactCall) { e.BodyBytes = 0 }, "exact.body_sha256"},
		"zero query, other hash":  {func(e *HostExactCall) { e.QuerySHA256 = strings.Repeat("0", 64) }, "exact.query_sha256"},
		"media type upper":        {func(e *HostExactCall) { e.MediaType = "Application/JSON" }, "exact.media_type"},
		"media type no slash":     {func(e *HostExactCall) { e.MediaType = "json" }, "exact.media_type"},
		"media type, zero ct":     {func(e *HostExactCall) { e.ContentTypeBytes, e.ContentTypeSHA256 = 0, emptyHex }, "exact.content_type_bytes"},
		"ct bytes, no media type": {func(e *HostExactCall) { e.MediaType = "" }, "exact.content_type_bytes"},
		"content type over 1 MiB": {func(e *HostExactCall) { e.ContentTypeBytes = MaxHostExactBytes + 1 }, "exact.content_type_bytes"},
		"encoding upper":          {func(e *HostExactCall) { e.ContentEncoding = "GZIP" }, "exact.content_encoding"},
		"encoding trailing comma": {func(e *HostExactCall) { e.ContentEncoding = "gzip," }, "exact.content_encoding"},
		"encoding over 64 bytes":  {func(e *HostExactCall) { e.ContentEncoding = strings.Repeat("a", 65) }, "exact.content_encoding"},
	} {
		s := hostExactGood()
		tc.mut(s.Exact)
		err := s.Validate()
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v, want it valid", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error naming %s", name, err, tc.want)
		}
	}
	// A body of exactly 1 MiB, and an empty query and Content-Type, are valid shapes; the encoding list is too.
	s := hostExactGood()
	s.Exact.BodyBytes = MaxHostExactBytes
	s.Exact.MediaType, s.Exact.ContentTypeBytes, s.Exact.ContentTypeSHA256 = "", 0, emptyHex
	s.Exact.ContentEncoding = "gzip, br"
	if err := s.Validate(); err != nil {
		t.Errorf("a 1 MiB body, no Content-Type and a two-coding list: %v", err)
	}
	// Without exact the v1 rules hold, and an exact key still has to be a valid one.
	v1 := HostCallScope{Host: "api.example.com", Method: "POST", Path: "/admin"}
	v1.CallSHA256 = v1.ComputeKey()
	if err := v1.Validate(); err != nil || v1.CallSHA256 != HostCallKey("api.example.com", "POST", "/admin") {
		t.Errorf("a scope with no exact: err=%v key=%s, want today's key", err, v1.CallSHA256)
	}
}

// TestHostExactKey: ComputeKey uses the exact key when exact is present, the key names every one of the
// eleven values and the host, method and path, and differs by instance (Q8's key half).
func TestHostExactKey(t *testing.T) {
	s := hostExactGood()
	if s.ComputeKey() != HostExactKey(s.Host, s.Method, s.Path, *s.Exact) || s.ComputeKey() == HostCallKey(s.Host, s.Method, s.Path) {
		t.Fatal("ComputeKey does not use the exact key for an exact scope")
	}
	base := s.ComputeKey()
	other := func(mut func(*HostCallScope)) string { c := hostExactGood(); mut(&c); return c.ComputeKey() }
	for name, k := range map[string]string{
		"host":                other(func(c *HostCallScope) { c.Host = "api.example.org" }),
		"method":              other(func(c *HostCallScope) { c.Method = "PUT" }),
		"path":                other(func(c *HostCallScope) { c.Path = "/other" }),
		"scheme":              other(func(c *HostCallScope) { c.Exact.Scheme = "http" }),
		"port":                other(func(c *HostCallScope) { c.Exact.Port = 8443 }),
		"instance":            other(func(c *HostCallScope) { c.Exact.Instance = strings.Repeat("cd", 16) }),
		"query_sha256":        other(func(c *HostCallScope) { c.Exact.QuerySHA256 = strings.Repeat("1", 64) }),
		"query_bytes":         other(func(c *HostCallScope) { c.Exact.QueryBytes = 1 }),
		"media_type":          other(func(c *HostCallScope) { c.Exact.MediaType = "text/plain" }),
		"content_type_sha256": other(func(c *HostCallScope) { c.Exact.ContentTypeSHA256 = strings.Repeat("2", 64) }),
		"content_type_bytes":  other(func(c *HostCallScope) { c.Exact.ContentTypeBytes = 5 }),
		"content_encoding":    other(func(c *HostCallScope) { c.Exact.ContentEncoding = "gzip" }),
		"body_sha256":         other(func(c *HostCallScope) { c.Exact.BodySHA256 = strings.Repeat("3", 64) }),
		"body_bytes":          other(func(c *HostCallScope) { c.Exact.BodyBytes = 8 }),
	} {
		if k == base {
			t.Errorf("changing %s leaves the key unchanged", name)
		}
	}
	// Length prefixes keep a value from sliding into the next.
	a, b := *s.Exact, *s.Exact
	a.MediaType, a.ContentEncoding = "text/plain", "gzip"
	b.MediaType, b.ContentEncoding = "text/plaingzip", ""
	if HostExactKey("h", "GET", "/", a) == HostExactKey("h", "GET", "/", b) {
		t.Error("two exact calls whose values differ only where one slides into the next share a key")
	}
	// The exact key is a different key from the v1 one even with the same host, method and path.
	if !IsHostCallScope(json.RawMessage(`{"host":"api.example.com","call_sha256":"` + base + `"}`)) {
		t.Error("an exact scope is not a host call scope")
	}
}

// TestHostExactJSONKeys: an exact scope writes all eleven keys with no omission, a plain one writes none.
func TestHostExactJSONKeys(t *testing.T) {
	raw, err := json.Marshal(hostExactGood())
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Exact map[string]json.RawMessage `json:"exact"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	want := []string{"scheme", "port", "instance", "query_sha256", "query_bytes", "media_type", "content_type_sha256",
		"content_type_bytes", "content_encoding", "body_sha256", "body_bytes"}
	if len(m.Exact) != len(want) {
		t.Errorf("exact has %d keys, want %d: %s", len(m.Exact), len(want), raw)
	}
	for _, k := range want {
		if _, ok := m.Exact[k]; !ok {
			t.Errorf("exact is missing %q: %s", k, raw)
		}
	}
	plain, _ := json.Marshal(HostCallScope{Host: "h", Method: "GET", Path: "/"})
	if strings.Contains(string(plain), "exact") {
		t.Errorf("a plain scope writes an exact key: %s", plain)
	}
}
