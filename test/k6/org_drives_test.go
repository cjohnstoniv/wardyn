// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k6_test

// TestK6OrgDrives keeps an administrator's drive on the live org runner and proves it end to end through the real org
// and runnerd: scripts/k6-kind-conformance.sh creates the drive (a static claim, allocated to the security operator the
// suite runs as), seeds the claim in the runs namespace, installs runnerd with drives.enabled, and stages an older
// published wardynd beside the org's. It runs ahead of TestK6Org, which revokes the runner as its last case (go test
// runs the files in name order), and leaves the org as it found it: the switch off, no place, no pool, no older server.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gkWindow is how long a replica must have watched the database's sessions before it answers a place write: the sample
// window (two minutes) and a margin.
const gkWindow = 130 * time.Second

// gkStage is what the script staged: the drive, its claim and the seed the claim holds, and the older wardynd.
type gkStage struct {
	driveID, claim, seed, seedFile, driveErr string
	oldAddr, oldVersion, oldDeploy, oldErr   string
}

func gkStageFromEnv() gkStage {
	return gkStage{
		driveID: os.Getenv("K6_ORGDRIVE_ID"), claim: os.Getenv("K6_ORGDRIVE_CLAIM"), seed: os.Getenv("K6_ORGDRIVE_SEED"),
		seedFile: os.Getenv("K6_ORGDRIVE_SEED_FILE"), driveErr: os.Getenv("K6_ORGDRIVE_ERR"),
		oldAddr: os.Getenv("K6_OLD_ADDR"), oldVersion: os.Getenv("K6_OLD_VERSION"), oldDeploy: os.Getenv("K6_OLD_DEPLOY"),
		oldErr: os.Getenv("K6_OLD_ERR"),
	}
}

// gkCtx is the case state: what the script staged, the pool the member's runs use, and when the database last had a
// session of an older server (a place write waits gkWindow past it).
type gkCtx struct {
	gkStage
	pool       string
	quietFrom  time.Time
	drivesOff  bool // runnerd's WARDYN_RUNNERD_DRIVES is removed: the cleanup puts it back
	switchedOn bool
}

// gkNeedDrive stops a case whose drive the script could not stage, saying why.
func (g *gkCtx) gkNeedDrive(t *testing.T) {
	t.Helper()
	if g.driveErr != "" || g.driveID == "" || g.claim == "" {
		t.Fatalf("the harness staged no kept drive: %s", g.driveErr)
	}
}

// gkWaitQuiet waits until a replica that has watched the database since quietFrom has a full window of it.
func (g *gkCtx) gkWaitQuiet(t *testing.T) {
	t.Helper()
	if wait := time.Until(g.quietFrom.Add(gkWindow)); wait > 0 {
		note(t, "waiting %s for the fence's window of the database's sessions", wait.Round(time.Second))
		time.Sleep(wait)
	}
}

// gkSwitch sets features.org_runner_drives.enabled through PUT /site-config with the admin token: the document is read,
// the one key changed and the whole document put back.
func gkSwitch(t *testing.T, o *orgEnv, g *gkCtx, on bool) {
	t.Helper()
	var doc map[string]any
	if code, raw := o.api(t, o.adminToken, http.MethodGet, "/api/v1/site-config", nil, &doc); code != http.StatusOK {
		t.Fatalf("GET /site-config = %d %s", code, raw)
	}
	feats, _ := doc["features"].(map[string]any)
	if feats == nil {
		feats = map[string]any{}
	}
	feats["org_runner_drives"] = map[string]any{"enabled": on}
	doc["features"] = feats
	if code, raw := o.api(t, o.adminToken, http.MethodPut, "/api/v1/site-config", doc, nil); code != http.StatusOK {
		t.Fatalf("PUT /site-config (org_runner_drives %v) = %d %s", on, code, raw)
	}
	if on && !g.switchedOn {
		g.quietFrom = time.Now()
	}
	g.switchedOn = on
}

// gkAnswer is a place write's answer: the status, the JSON body when it is an object, and the raw text.
type gkAnswer struct {
	code int
	body map[string]any
	raw  string
}

func (a gkAnswer) str(key string) string {
	s, _ := a.body[key].(string)
	return s
}

// gkPut keeps the drive on the org runner in ns, as a super admin and with the operator's statement that no older
// server runs; extra fields join the body.
func gkPut(t *testing.T, o *orgEnv, g *gkCtx, ns string, extra map[string]any) gkAnswer {
	t.Helper()
	body := map[string]any{"runner_id": o.runnerID, "runs_namespace": ns, "old_servers_stopped": true}
	maps.Copy(body, extra)
	code, raw := o.api(t, o.adminToken, http.MethodPut, "/api/v1/drives/"+g.driveID+"/place", body, nil)
	a := gkAnswer{code: code, raw: raw}
	_ = json.Unmarshal([]byte(raw), &a.body)
	return a
}

// gkPlaces is GET /drives/places as a map of drive id to runs namespace.
func gkPlaces(t *testing.T, o *orgEnv) map[string]string {
	t.Helper()
	var out struct {
		Places []struct {
			DriveID       string `json:"drive_id"`
			RunnerID      string `json:"runner_id"`
			RunsNamespace string `json:"runs_namespace"`
		} `json:"places"`
	}
	if code, raw := o.api(t, o.adminToken, http.MethodGet, "/api/v1/drives/places", nil, &out); code != http.StatusOK {
		t.Fatalf("GET /drives/places = %d %s", code, raw)
	}
	got := map[string]string{}
	for _, p := range out.Places {
		if p.RunnerID != o.runnerID {
			t.Fatalf("place of drive %s names runner %s, want the org runner %s", p.DriveID, p.RunnerID, o.runnerID)
		}
		got[p.DriveID] = p.RunsNamespace
	}
	return got
}

// gkPool is the pool the member's runs use, created on first use. The org runner joins it in the runs namespace by
// name: a membership that leaves the namespace out cannot hold a place. The runner is in no other pool, so the pool
// is deleted when the test ends and TestK6Org's own pool can take the runner.
func gkPool(t *testing.T, o *orgEnv, g *gkCtx) string {
	t.Helper()
	if g.pool != "" {
		return g.pool
	}
	var p struct {
		ID string `json:"id"`
	}
	if code, raw := o.api(t, o.secToken, http.MethodPost, "/api/v1/runner-pools", map[string]any{"name": "k6-drives-" + short()}, &p); code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create pool = %d %s", code, raw)
	}
	g.pool = p.ID
	if code, raw := o.api(t, o.secToken, http.MethodPut, "/api/v1/runner-pools/"+p.ID+"/runners/"+o.runnerID, map[string]any{"runs_namespace": o.runsNS}, nil); code >= 300 {
		t.Fatalf("add runner to pool in %s = %d %s", o.runsNS, code, raw)
	}
	o.poolID = p.ID
	return p.ID
}

// gkDrives is the run request's drives list: the one kept drive.
func gkDrives(g *gkCtx) []map[string]any { return []map[string]any{{"drive_id": g.driveID}} }

// gkRunBody is the member's run request that attaches the drive, to the pool whose membership names the namespace.
func gkRunBody(t *testing.T, o *orgEnv, g *gkCtx) map[string]any {
	t.Helper()
	return map[string]any{"agent": "claude-code", "task": "sleep 3000", "placement": "local", "runner_pool_id": gkPool(t, o, g),
		"inline_policy": orgPolicy(nil), "drives": gkDrives(g)}
}

// gkHTTPClient is o.http dialling addr, a Service of this org's namespace, in place of the org Service's address.
func gkHTTPClient(t *testing.T, o *orgEnv, addr string) *http.Client {
	t.Helper()
	pem, err := os.ReadFile(must(t, "K6_ORG_CA"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pem)
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: o.orgHost, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
	}}
}

// gkTraffic sends a request through each of two Services every two seconds until stopped: the mixed serving traffic
// of an older and a newer server that share one database.
type gkTraffic struct {
	halt                       chan struct{}
	done                       chan struct{}
	once                       sync.Once
	candidate, older, olderErr atomic.Int64
}

func gkStartTraffic(o *orgEnv, older *http.Client) *gkTraffic {
	tr := &gkTraffic{halt: make(chan struct{}), done: make(chan struct{})}
	get := func(c *http.Client) bool {
		req, err := http.NewRequest(http.MethodGet, "https://"+o.orgHost+"/api/v1/runners", nil)
		if err != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+o.adminToken)
		resp, err := c.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode < 500
	}
	go func() {
		defer close(tr.done)
		for {
			if get(o.http) {
				tr.candidate.Add(1)
			}
			if get(older) {
				tr.older.Add(1)
			} else {
				tr.olderErr.Add(1)
			}
			select {
			case <-tr.halt:
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
	return tr
}

func (tr *gkTraffic) stop() {
	tr.once.Do(func() { close(tr.halt) })
	<-tr.done
}

// gkOldDown scales the older wardynd to 0 and removes it with its Service, then starts the quiet time a place write
// needs. It tolerates an older server that was never staged.
func gkOldDown(t *testing.T, o *orgEnv, g *gkCtx) {
	t.Helper()
	if g.oldDeploy == "" {
		return
	}
	kc := []string{"--kubeconfig", o.adminKC, "-n", o.orgNS}
	_ = exec.Command("kubectl", append(kc, "scale", "deployment/"+g.oldDeploy, "--replicas=0")...).Run()
	_ = exec.Command("kubectl", append(kc, "wait", "--for=delete", "pod", "-l", "app="+g.oldDeploy, "--timeout=120s")...).Run()
	_ = exec.Command("kubectl", append(kc, "delete", "deployment/"+g.oldDeploy, "service/"+g.oldDeploy, "--ignore-not-found", "--wait=false")...).Run()
	g.quietFrom = time.Now()
}

// gkOldSeen is the drive.place.old_client_seen rows since `since` that name a session of the older release.
func gkOldSeen(t *testing.T, o *orgEnv, g *gkCtx, since time.Time) []auditRow {
	t.Helper()
	var rows []auditRow
	path := "/api/v1/audit?action=drive.place.old_client_seen&limit=200&since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	if code, raw := o.api(t, o.adminToken, http.MethodGet, path, nil, &rows); code != http.StatusOK {
		t.Fatalf("GET audit = %d %s", code, raw)
	}
	var out []auditRow
	for _, r := range rows {
		if strings.HasPrefix(r.Target, "wardynd/"+g.oldVersion+"/") {
			out = append(out, r)
		}
	}
	return out
}

// gkSessionLabels reads the labels of a 409's sessions.
func gkSessionLabels(a gkAnswer) []string {
	var out []string
	list, _ := a.body["sessions"].([]any)
	for _, s := range list {
		if m, ok := s.(map[string]any); ok {
			if l, ok := m["label"].(string); ok {
				out = append(out, l)
			}
		}
	}
	return out
}

// gkCaseOld is the older-server case: a real older wardynd that serves beside the org's, against the same database, blocks every
// place write until it stops, and an older writer that comes back is recorded and blocks them again.
func gkCaseOld(t *testing.T, o *orgEnv, g *gkCtx) {
	g.gkNeedDrive(t)
	if g.oldErr != "" || g.oldAddr == "" || g.oldVersion == "" {
		t.Fatalf("the harness staged no older wardynd: %s", g.oldErr)
	}
	defer func() {
		if t.Failed() {
			for _, args := range [][]string{{"-n", o.orgNS, "get", "pods", "-o", "wide"}, {"-n", o.orgNS, "logs", "deployment/" + g.oldDeploy, "--tail=40"}} {
				out, _ := exec.Command("kubectl", append([]string{"--kubeconfig", o.adminKC}, args...)...).CombinedOutput()
				t.Logf("kubectl %s:\n%s", strings.Join(args, " "), out)
			}
		}
		gkOldDown(t, o, g)
	}()
	traffic := gkStartTraffic(o, gkHTTPClient(t, o, g.oldAddr))
	defer traffic.stop()

	// Step 4: with the older server serving, the first place write after a full window of the switch being on is refused.
	gkSwitch(t, o, g, true)
	on := time.Now()
	time.Sleep(time.Until(on.Add(gkWindow)))
	a := gkPut(t, o, g, o.runsNS, nil)
	labels := gkSessionLabels(a)
	if a.code != http.StatusConflict || a.str("reason") != "drive_place_old_server" ||
		!slices.ContainsFunc(labels, func(l string) bool { return strings.HasPrefix(l, "wardynd/"+g.oldVersion+"/") }) {
		t.Fatalf("PUT place beside the older wardynd %s = %d %s, want 409 drive_place_old_server naming wardynd/%s/...", g.oldVersion, a.code, a.raw, g.oldVersion)
	}
	// The same write carrying a digest of an earlier answer is refused alike: nothing overrides an older server.
	a2 := gkPut(t, o, g, o.runsNS, map[string]any{"confirm_sessions_digest": strings.Repeat("0", 64)})
	if a2.code != http.StatusConflict || a2.str("reason") != "drive_place_old_server" {
		t.Fatalf("PUT place with a confirm_sessions_digest = %d %s, want 409 drive_place_old_server", a2.code, a2.raw)
	}
	if places := gkPlaces(t, o); len(places) != 0 {
		t.Fatalf("places listed after two refused writes: %v", places)
	}
	note(t, "older wardynd %s serving beside the org's: PUT place 409 drive_place_old_server naming %v, with and without a digest, no place listed", g.oldVersion, labels)

	// Step 5: stop the older server, wait a window, and the write is accepted.
	kc := []string{"--kubeconfig", o.adminKC, "-n", o.orgNS}
	sh(t, "kubectl", append(kc, "scale", "deployment/"+g.oldDeploy, "--replicas=0")...)
	_ = exec.Command("kubectl", append(kc, "wait", "--for=delete", "pod", "-l", "app="+g.oldDeploy, "--timeout=120s")...).Run()
	traffic.stop()
	if traffic.candidate.Load() == 0 || traffic.older.Load() == 0 {
		t.Fatalf("mixed traffic reached the org %d times and the older wardynd %d times (%d refused), want both served", traffic.candidate.Load(), traffic.older.Load(), traffic.olderErr.Load())
	}
	stopped := time.Now()
	time.Sleep(time.Until(stopped.Add(gkWindow)))
	a = gkPut(t, o, g, o.runsNS, nil)
	if a.code == http.StatusConflict && a.str("reason") == "drive_place_unknown_sessions" {
		// A session of the org's own database login that names no release (an operator's psql is one): check it, then confirm.
		note(t, "unknown sessions %v: confirming digest %s", gkSessionLabels(a), a.str("sessions_digest"))
		a = gkPut(t, o, g, o.runsNS, map[string]any{"confirm_sessions_digest": a.str("sessions_digest")})
	}
	if a.code != http.StatusOK {
		t.Fatalf("PUT place a window after the older wardynd stopped = %d %s, want 200", a.code, a.raw)
	}
	note(t, "after the older wardynd stopped and a window passed: PUT place 200; mixed traffic served the org %d and the older wardynd %d times", traffic.candidate.Load(), traffic.older.Load())

	// Step 6: the older writer comes back (its Deployment keeps the unknown-migration break-glass). The place exists, so
	// the org records it within one sample, and a write that moves the place is refused whatever the body says. Its
	// run traffic is not blocked in this release, so nothing is asserted about runs.
	since := time.Now()
	sh(t, "kubectl", append(kc, "scale", "deployment/"+g.oldDeploy, "--replicas=1")...)
	sh(t, "kubectl", append(kc, "rollout", "status", "deployment/"+g.oldDeploy, "--timeout=240s")...)
	var seen []auditRow
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(2 * time.Second) {
		if seen = gkOldSeen(t, o, g, since); len(seen) > 0 || time.Now().After(deadline) {
			break
		}
	}
	if len(seen) != 1 {
		t.Fatalf("drive.place.old_client_seen rows naming the older wardynd within 30 s of its return = %d, want 1: %+v", len(seen), seen)
	}
	moved := gkPut(t, o, g, must(t, "K6_EXTRA_RUNS_NS"), map[string]any{"confirm_sessions_digest": strings.Repeat("0", 64)})
	if moved.code != http.StatusConflict || moved.str("reason") != "drive_place_old_server" {
		t.Fatalf("PUT that moves the place with the older writer back = %d %s, want 409 drive_place_old_server", moved.code, moved.raw)
	}
	if places := gkPlaces(t, o); places[g.driveID] != o.runsNS {
		t.Fatalf("places after the refused move = %v, want the drive still in %s", places, o.runsNS)
	}
	note(t, "older writer back: one drive.place.old_client_seen row naming %s; PUT that moves the place 409 drive_place_old_server", seen[0].Target)

	// Step 7, logged only: without the break-glass the older Deployment's boot is refused.
	sh(t, "kubectl", append(kc, "scale", "deployment/"+g.oldDeploy, "--replicas=0")...)
	_ = exec.Command("kubectl", append(kc, "wait", "--for=delete", "pod", "-l", "app="+g.oldDeploy, "--timeout=120s")...).Run()
	_ = exec.Command("kubectl", append(kc, "set", "env", "deployment/"+g.oldDeploy, "WARDYN_ALLOW_UNKNOWN_MIGRATIONS-")...).Run()
	_ = exec.Command("kubectl", append(kc, "scale", "deployment/"+g.oldDeploy, "--replicas=1")...).Run()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Second) {
		if out, _ := exec.Command("kubectl", append(kc, "logs", "deployment/"+g.oldDeploy, "--tail=5")...).CombinedOutput(); strings.Contains(strings.ToLower(string(out)), "migration") {
			t.Logf("older wardynd without the break-glass (logged, not asserted): %s", strings.TrimSpace(string(out)))
			break
		}
	}
}

// gkCasePlaceKept: a super admin keeps the drive on the runner, in the runs namespace.
func gkCasePlaceKept(t *testing.T, o *orgEnv, g *gkCtx) {
	g.gkNeedDrive(t)
	g.gkWaitQuiet(t)
	a := gkPut(t, o, g, o.runsNS, nil)
	if a.code != http.StatusOK || a.str("runner_id") != o.runnerID || a.str("runs_namespace") != o.runsNS || a.str("drive_id") != g.driveID {
		t.Fatalf("PUT place = %d %s, want 200 for drive %s on runner %s in %s", a.code, a.raw, g.driveID, o.runnerID, o.runsNS)
	}
	if places := gkPlaces(t, o); places[g.driveID] != o.runsNS {
		t.Fatalf("GET /drives/places = %v, want drive %s in %s", places, g.driveID, o.runsNS)
	}
	note(t, "drive %s kept on runner %s in %s: PUT 200, listed by GET /drives/places", g.driveID, o.runnerID, o.runsNS)
}

// gkMeDrive is the part of a GET /me/drives entry the case reads.
type gkMeDrive struct {
	ID                string `json:"id"`
	Target            string `json:"target"`
	Writable          bool   `json:"writable"`
	UnavailableReason string `json:"unavailable_reason"`
}

// gkCaseMemberRun: a member's run lands on the runner, reads the claim and cannot write it.
func gkCaseMemberRun(t *testing.T, o *orgEnv, g *gkCtx) {
	g.gkNeedDrive(t)
	o.sched(t, o.schedNode) // the claim's volume is on this node
	pool := gkPool(t, o, g)
	var cat struct {
		Drives      []gkMeDrive `json:"drives"`
		Unavailable string      `json:"unavailable"`
	}
	if code, raw := o.api(t, o.secToken, http.MethodGet, "/api/v1/me/drives?runner_pool_id="+pool, nil, &cat); code != http.StatusOK {
		t.Fatalf("GET /me/drives = %d %s", code, raw)
	}
	i := slices.IndexFunc(cat.Drives, func(d gkMeDrive) bool { return d.ID == g.driveID })
	if i < 0 || cat.Drives[i].UnavailableReason != "" || cat.Drives[i].Target == "" || cat.Drives[i].Writable {
		t.Fatalf("the member's catalogue = %+v (unavailable %q), want the read-only drive %s mountable in pool %s", cat.Drives, cat.Unavailable, g.driveID, pool)
	}
	target := cat.Drives[i].Target
	id := o.live(t, map[string]any{"drives": gkDrives(g)})
	if r := o.run(t, id); r.RunnerID != o.runnerID {
		t.Fatalf("run %s on runner %q, want the org runner %s", id, r.RunnerID, o.runnerID)
	}
	var pod struct {
		Spec struct {
			Volumes []struct {
				Name string `json:"name"`
				PVC  *struct {
					ClaimName string `json:"claimName"`
				} `json:"persistentVolumeClaim"`
			} `json:"volumes"`
			Containers []struct {
				Name         string `json:"name"`
				VolumeMounts []struct {
					Name      string `json:"name"`
					MountPath string `json:"mountPath"`
					ReadOnly  bool   `json:"readOnly"`
				} `json:"volumeMounts"`
			} `json:"containers"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(o.kubectl(t, "-n", o.runsNS, "get", "pod", "wardyn-agent-"+id, "-o", "json")), &pod); err != nil {
		t.Fatal(err)
	}
	volume := ""
	for _, v := range pod.Spec.Volumes {
		if v.PVC != nil && v.PVC.ClaimName == g.claim {
			volume = v.Name
		}
	}
	if volume == "" {
		t.Fatalf("pod wardyn-agent-%s mounts no claim %s: %+v", id, g.claim, pod.Spec.Volumes)
	}
	readOnly := false
	for _, c := range pod.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if c.Name == "agent" && m.Name == volume && m.MountPath == target {
				readOnly = m.ReadOnly
			}
		}
	}
	if !readOnly {
		t.Fatalf("the agent's mount of %s at %s is not read-only: %+v", g.claim, target, pod.Spec.Containers)
	}
	got := strings.TrimSpace(o.kubectl(t, "-n", o.runsNS, "exec", "wardyn-agent-"+id, "-c", "agent", "--", "cat", target+"/"+g.seedFile))
	if got != g.seed {
		t.Fatalf("the agent read %q from %s/%s, want the seed %q", got, target, g.seedFile, g.seed)
	}
	out, _ := exec.Command("kubectl", "--kubeconfig", o.adminKC, "-n", o.runsNS, "exec", "wardyn-agent-"+id, "-c", "agent", "--",
		"sh", "-c", "touch "+target+"/k6-write 2>&1; echo rc=$?").CombinedOutput()
	if s := strings.TrimSpace(string(out)); !strings.Contains(s, "rc=") || strings.HasSuffix(s, "rc=0") {
		t.Fatalf("a write to the read-only claim answered %q, want it refused", s)
	}
	o.waitAudit(t, id, 30*time.Second, "run.drive.mount naming the claim", func(a auditRow) bool {
		return a.Action == "run.drive.mount" && strings.Contains(string(a.Data), g.claim)
	})
	note(t, "run %s on runner %s: claim %s mounted read-only at %s, seed read, write refused (%s), run.drive.mount audited", id, o.runnerID, g.claim, target, strings.TrimSpace(string(out)))
}

// gkCaseUnservedNamespace: a place naming a namespace the runner does not serve is refused at write, from its live caps.
func gkCaseUnservedNamespace(t *testing.T, o *orgEnv, g *gkCtx) {
	g.gkNeedDrive(t)
	before := gkPlaces(t, o)
	a := gkPut(t, o, g, "wardyn-k6-notserved", nil)
	if a.code != http.StatusUnprocessableEntity || a.str("reason") != "drive_place_refused" || !strings.Contains(a.str("error"), "does not mount drives in namespace") {
		t.Fatalf("PUT place in a namespace the runner does not serve = %d %s, want 422 drive_place_refused naming the namespace", a.code, a.raw)
	}
	if after := gkPlaces(t, o); !maps.Equal(before, after) {
		t.Fatalf("places changed by a refused write: %v, now %v", before, after)
	}
	note(t, "PUT place in wardyn-k6-notserved: %d %s", a.code, a.str("error"))
}

// gkCaseSwitchOff: with the switch off the place holds, a write is refused, and the next run with the drive is refused.
func gkCaseSwitchOff(t *testing.T, o *orgEnv, g *gkCtx) {
	g.gkNeedDrive(t)
	gkSwitch(t, o, g, false)
	defer gkSwitch(t, o, g, true)
	a := gkPut(t, o, g, o.runsNS, nil)
	if a.code != http.StatusForbidden || a.str("reason") != "org_runner_drives_off" {
		t.Fatalf("PUT place with the switch off = %d %s, want 403 org_runner_drives_off", a.code, a.raw)
	}
	if places := gkPlaces(t, o); places[g.driveID] != o.runsNS {
		t.Fatalf("GET /drives/places with the switch off = %v, want the place held in %s", places, o.runsNS)
	}
	code, raw := o.api(t, o.secToken, http.MethodPost, "/api/v1/runs", gkRunBody(t, o, g), nil)
	var refusal map[string]any
	_ = json.Unmarshal([]byte(raw), &refusal)
	if code != http.StatusUnprocessableEntity || refusal["reason"] != "drive_not_in_pool" {
		t.Fatalf("POST /runs with the kept drive and the switch off = %d %s, want 422 drive_not_in_pool", code, raw)
	}
	note(t, "switch off: PUT place 403 org_runner_drives_off, place still listed, POST /runs %d %v", code, refusal["error"])
}

// gkSetRunnerdDrives turns the runner's WARDYN_RUNNERD_DRIVES on or off, the setting the chart's drives.enabled
// renders, and waits for runnerd to be back online.
func gkSetRunnerdDrives(t *testing.T, o *orgEnv, g *gkCtx, on bool) {
	t.Helper()
	arg := "WARDYN_RUNNERD_DRIVES-"
	if on {
		arg = "WARDYN_RUNNERD_DRIVES=1"
	}
	g.drivesOff = !on
	o.kubectl(t, "-n", o.ownNS, "set", "env", "deployment/"+o.deploy, "-c", "runnerd", arg)
	o.kubectl(t, "-n", o.ownNS, "rollout", "status", "deployment/"+o.deploy, "--timeout=240s")
	o.online(t, 3*time.Minute)
}

// gkCaseRunnerDrivesOff: a runner that does not mount drives (drives.enabled off in its chart) refuses the place write.
func gkCaseRunnerDrivesOff(t *testing.T, o *orgEnv, g *gkCtx) {
	g.gkNeedDrive(t)
	gkSetRunnerdDrives(t, o, g, false)
	var a gkAnswer
	// The org learns the runner's caps from its new session; a write that lands before then is accepted and repeated.
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Second) {
		if a = gkPut(t, o, g, o.runsNS, nil); a.code == http.StatusUnprocessableEntity {
			break
		}
	}
	if a.code != http.StatusUnprocessableEntity || a.str("reason") != "drive_place_refused" || !strings.Contains(a.str("error"), "does not mount drives") {
		t.Fatalf("PUT place with drives off on the runner = %d %s, want 422 drive_place_refused", a.code, a.raw)
	}
	note(t, "runner without WARDYN_RUNNERD_DRIVES: PUT place %d %s", a.code, a.str("error"))
	gkSetRunnerdDrives(t, o, g, true)
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Second) {
		if a = gkPut(t, o, g, o.runsNS, nil); a.code == http.StatusOK {
			break
		}
	}
	if a.code != http.StatusOK {
		t.Fatalf("PUT place with drives back on = %d %s, want 200", a.code, a.raw)
	}
}

func TestK6OrgDrives(t *testing.T) {
	if os.Getenv("WARDYN_TEST_K6") != "1" {
		t.Skip("WARDYN_TEST_K6=1 not set; run scripts/k6-kind-conformance.sh")
	}
	o := newOrgEnv(t)
	g := &gkCtx{gkStage: gkStageFromEnv(), quietFrom: time.Now()}
	o.online(t, time.Minute)
	var results []string
	kase := func(name string, fn func(t *testing.T, o *orgEnv, g *gkCtx)) {
		var status, detail string
		t.Run(name, func(t *testing.T) {
			defer func() {
				if ids := o.runs.take(); t.Failed() {
					o.dumpFailure(t, ids)
				}
			}()
			defer func() {
				detail = notes(t)
				switch {
				case t.Failed():
					status = "FAIL"
				case t.Skipped():
					status = skipStatus(t)
				default:
					status = "PASS"
				}
			}()
			fn(t, o, g)
		})
		results = append(results, fmt.Sprintf("K6-CASE\t%s\t%s\t%s", name, status, detail))
	}
	// Leave the org as found: the member's runs ended, the place removed, the switch off, runnerd mounting drives, no
	// older server and no pool of ours, so TestK6Org takes the runner into its own pool.
	t.Cleanup(func() {
		if g.drivesOff {
			gkSetRunnerdDrives(t, o, g, true)
		}
		gkOldDown(t, o, g)
		if g.driveID != "" {
			o.api(t, o.adminToken, http.MethodDelete, "/api/v1/drives/"+g.driveID+"/place", nil, nil)
		}
		if g.switchedOn {
			gkSwitch(t, o, g, false)
		}
		if g.pool != "" {
			o.api(t, o.secToken, http.MethodDelete, "/api/v1/runner-pools/"+g.pool, nil, nil)
		}
	})
	kase("drives-old-wardynd-fence", gkCaseOld)
	kase("drives-place-kept", gkCasePlaceKept)
	kase("drives-member-run-reads-claim-read-only", gkCaseMemberRun)
	kase("drives-place-unserved-namespace-refused", gkCaseUnservedNamespace)
	kase("drives-switch-off-refuses-run", gkCaseSwitchOff)
	kase("drives-runner-drives-off-refuses-place", gkCaseRunnerDrivesOff)
	for _, r := range results {
		fmt.Println(r)
	}
}
