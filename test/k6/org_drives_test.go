// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k6_test

// TestK6OrgDrives keeps an administrator's drive on the live org runner and proves it end to end through the real org
// and runnerd: scripts/k6-kind-conformance.sh stages an older published wardynd on the database before the org's wardynd
// first migrates it, creates the drive (a static claim, allocated to an ordinary member), seeds the claim in the runs
// namespace, and installs runnerd with drives.enabled. The script runs this test alone, then TestK6Org alone (which
// revokes the runner as its last case), so neither depends on file order. This test leaves the org as it found it: the
// switch off, no place, no pool, no older server.

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// gkWindow is how long a replica must have watched the database's sessions before it answers a place write: the sample
// window (two minutes) and a margin.
const gkWindow = 130 * time.Second

// gkStage is what the script staged: the drive, its claim and the seed the claim holds, and the older wardynd.
type gkStage struct {
	driveID, claim, seed, seedFile, driveErr, memberToken string
	oldVersion, oldUID, oldRestarts, oldMigBefore, oldErr string
}

func gkStageFromEnv() gkStage {
	return gkStage{
		driveID: os.Getenv("K6_ORGDRIVE_ID"), claim: os.Getenv("K6_ORGDRIVE_CLAIM"), seed: os.Getenv("K6_ORGDRIVE_SEED"),
		seedFile: os.Getenv("K6_ORGDRIVE_SEED_FILE"), driveErr: os.Getenv("K6_ORGDRIVE_ERR"), memberToken: os.Getenv("K6_ORG_MEMBER_TOKEN"),
		oldVersion: os.Getenv("K6_OLD_VERSION"), oldUID: os.Getenv("K6_OLD_POD_UID"), oldRestarts: os.Getenv("K6_OLD_RESTARTS"),
		oldMigBefore: os.Getenv("K6_OLD_MIG_BEFORE"), oldErr: os.Getenv("K6_OLD_ERR"),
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
	if g.driveErr != "" || g.driveID == "" || g.claim == "" || g.memberToken == "" {
		t.Fatalf("the harness staged no kept drive and member: %s", g.driveErr)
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

// gkMemberLive launches the member's run with the drive, as the member, and waits for its proxy and agent pods; the
// operator's token only reads the run and ends it.
func gkMemberLive(t *testing.T, o *orgEnv, g *gkCtx) string {
	t.Helper()
	var r orgRun
	code, raw := o.api(t, g.memberToken, http.MethodPost, "/api/v1/runs", gkRunBody(t, o, g), &r)
	if code != http.StatusCreated && code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("POST /runs as the member = %d %s", code, raw)
	}
	t.Cleanup(func() { o.api(t, o.secToken, http.MethodPost, "/api/v1/runs/"+r.ID+"/kill", nil, nil) })
	o.runs.add(r.ID)
	o.waitState(t, r.ID, 4*time.Minute, "RUNNING")
	for _, pod := range []string{"wardyn-proxy-" + r.ID, "wardyn-agent-" + r.ID} {
		o.kubectl(t, "-n", o.runsNS, "wait", "--for=condition=Ready", "pod/"+pod, "--timeout=180s")
	}
	return r.ID
}

// gkOldName and gkOldAuth are the older wardynd's Deployment and Service, and the Secret it serves with. They are fixed
// names, so a cleanup needs nothing the script recorded.
const (
	gkOldName = "k6-old-wardynd"
	gkOldAuth = "k6-old-wardynd-auth"
)

// gkTrafficEvery is how often each peer is asked; gkTrafficGap is the longest the evidence may go without a success.
const (
	gkTrafficEvery = 2 * time.Second
	gkTrafficGap   = 10 * time.Second
)

// gkKubectl runs kubectl under the admin kubeconfig and returns its combined output and error, never failing the test.
func gkKubectl(o *orgEnv, args ...string) (string, error) {
	out, err := exec.Command("kubectl", append([]string{"--kubeconfig", o.adminKC}, args...)...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// gkOldProc is the older wardynd's ready pod as the cluster reports it.
type gkOldProc struct {
	uid, name string
	restarts  int
	started   time.Time // the pod's start
	ready     time.Time // when the pod became Ready
}

// gkOldPod reads the older wardynd's pods and returns the one running, ready pod; it fails unless there is exactly one.
func gkOldPod(t *testing.T, o *orgEnv) gkOldProc {
	t.Helper()
	var list struct {
		Items []struct {
			Metadata struct {
				UID  string `json:"uid"`
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Phase      string    `json:"phase"`
				StartTime  time.Time `json:"startTime"`
				Conditions []struct {
					Type               string    `json:"type"`
					Status             string    `json:"status"`
					LastTransitionTime time.Time `json:"lastTransitionTime"`
				} `json:"conditions"`
				ContainerStatuses []struct {
					RestartCount int `json:"restartCount"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	out, err := gkKubectl(o, "-n", o.orgNS, "get", "pods", "-l", "app="+gkOldName, "-o", "json")
	if err != nil {
		t.Fatalf("list the older wardynd's pods: %v: %s", err, out)
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	var found []gkOldProc
	for _, it := range list.Items {
		if it.Status.Phase != "Running" {
			continue
		}
		p := gkOldProc{uid: it.Metadata.UID, name: it.Metadata.Name, started: it.Status.StartTime}
		for _, c := range it.Status.ContainerStatuses {
			p.restarts += c.RestartCount
		}
		isReady := false
		for _, c := range it.Status.Conditions {
			if c.Type == "Ready" && c.Status == "True" {
				p.ready, isReady = c.LastTransitionTime, true
			}
		}
		if isReady {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		t.Fatalf("the older wardynd has %d ready pods (%d listed), want exactly one", len(found), len(list.Items))
	}
	return found[0]
}

// gkForward is a loopback-bound port-forward to the older wardynd's ClusterIP Service, and an HTTP client that dials it
// with the org's CA and the org's name verified: the Service has no NodePort. stop ends the forward.
func gkForward(t *testing.T, o *orgEnv) (client *http.Client, stop func()) {
	t.Helper()
	// kubectl picks a free local port and names it on stdout, so no port is freed and then reused.
	pr, pw := io.Pipe()
	cmd := exec.Command("kubectl", "--kubeconfig", o.adminKC, "-n", o.orgNS, "port-forward", "--address", "127.0.0.1", "service/"+gkOldName, ":8080")
	cmd.Stdout = pw
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the port-forward: %v", err)
	}
	var once sync.Once
	stop = func() {
		once.Do(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			_ = pw.Close()
		})
	}
	ports := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			rest, ok := strings.CutPrefix(sc.Text(), "Forwarding from 127.0.0.1:")
			if p, _, cut := strings.Cut(rest, " "); ok && cut {
				select {
				case ports <- p:
				default:
				}
			}
		}
		_, _ = io.Copy(io.Discard, pr)
	}()
	var addr string
	select {
	case p := <-ports:
		addr = net.JoinHostPort("127.0.0.1", p)
	case <-time.After(30 * time.Second):
		stop()
		t.Fatalf("the port-forward to service/%s never named its local port", gkOldName)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Second) {
		if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatalf("the port-forward to service/%s never listened on %s", gkOldName, addr)
		}
	}
	pem, err := os.ReadFile(must(t, "K6_ORG_CA"))
	if err != nil {
		stop()
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pem)
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: o.orgHost, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
	}}, stop
}

// gkPeer is one server's evidence: when it answered the expected 200, and how often it did not.
type gkPeer struct {
	ok    []time.Time
	fails int
}

// gkTraffic asks each of two servers for GET /api/v1/site-config, as the admin, every gkTrafficEvery until stopped. Only a
// 200 is a success: a 401, 403, 404, a redirect or a 5xx is not.
type gkTraffic struct {
	mu               sync.Mutex
	halt, done       chan struct{}
	once             sync.Once
	started, stopped time.Time
	candidate, older gkPeer
}

func gkStartTraffic(o *orgEnv, older *http.Client) *gkTraffic {
	tr := &gkTraffic{halt: make(chan struct{}), done: make(chan struct{}), started: time.Now()}
	ask := func(c *http.Client) int {
		req, err := http.NewRequest(http.MethodGet, "https://"+o.orgHost+"/api/v1/site-config", nil)
		if err != nil {
			return 0
		}
		req.Header.Set("Authorization", "Bearer "+o.adminToken)
		resp, err := c.Do(req)
		if err != nil {
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	record := func(p *gkPeer, status int) {
		tr.mu.Lock()
		defer tr.mu.Unlock()
		if status == http.StatusOK {
			p.ok = append(p.ok, time.Now())
		} else {
			p.fails++
		}
	}
	go func() {
		defer close(tr.done)
		for {
			record(&tr.candidate, ask(o.http))
			record(&tr.older, ask(older))
			select {
			case <-tr.halt:
				return
			case <-time.After(gkTrafficEvery):
			}
		}
	}()
	return tr
}

func (tr *gkTraffic) stop() {
	tr.once.Do(func() {
		close(tr.halt)
		<-tr.done
		tr.mu.Lock()
		tr.stopped = time.Now()
		tr.mu.Unlock()
	})
}

// verify checks that each server answered 200 with no gap longer than gkTrafficGap from the start to the stop, and returns
// the evidence as a sentence.
func (tr *gkTraffic) verify() (string, error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var parts []string
	for _, p := range []struct {
		name string
		peer gkPeer
	}{{"the org's wardynd", tr.candidate}, {"the older wardynd", tr.older}} {
		if len(p.peer.ok) == 0 {
			return "", fmt.Errorf("%s never answered 200 to GET /api/v1/site-config (%d other answers)", p.name, p.peer.fails)
		}
		maxGap := p.peer.ok[0].Sub(tr.started)
		for i := 1; i < len(p.peer.ok); i++ {
			maxGap = max(maxGap, p.peer.ok[i].Sub(p.peer.ok[i-1]))
		}
		maxGap = max(maxGap, tr.stopped.Sub(p.peer.ok[len(p.peer.ok)-1]))
		if maxGap > gkTrafficGap {
			return "", fmt.Errorf("%s went %s without a 200 (%d answers, %d other); the limit is %s", p.name, maxGap.Round(time.Second), len(p.peer.ok), p.peer.fails, gkTrafficGap)
		}
		parts = append(parts, fmt.Sprintf("%s %d x 200, longest gap %s, %d other", p.name, len(p.peer.ok), maxGap.Round(time.Second), p.peer.fails))
	}
	return fmt.Sprintf("GET /api/v1/site-config every %s from %s to %s: %s", gkTrafficEvery, tr.started.Format("15:04:05"), tr.stopped.Format("15:04:05"), strings.Join(parts, "; ")), nil
}

// gkOldDown removes the older wardynd, its Service and its Secret by their fixed names, then proves nothing of it is left, so
// no older sweeper survives into a later case. Every error is reported. It then starts the quiet time a place write needs.
func gkOldDown(t *testing.T, o *orgEnv, g *gkCtx) {
	t.Helper()
	if out, err := gkKubectl(o, "-n", o.orgNS, "delete", "deployment/"+gkOldName, "service/"+gkOldName, "secret/"+gkOldAuth,
		"--ignore-not-found", "--wait=true", "--timeout=120s"); err != nil {
		t.Errorf("delete the older wardynd: %v: %s", err, out)
	}
	var left string
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(2 * time.Second) {
		objs, err1 := gkKubectl(o, "-n", o.orgNS, "get", "deployment/"+gkOldName, "service/"+gkOldName, "secret/"+gkOldAuth, "-o", "name", "--ignore-not-found")
		pods, err2 := gkKubectl(o, "-n", o.orgNS, "get", "pods", "-l", "app="+gkOldName, "-o", "name")
		left = strings.TrimSpace(objs + "\n" + pods)
		if err1 != nil || err2 != nil {
			left += fmt.Sprintf(" (checking: %v, %v)", err1, err2)
		}
		if left == "" || time.Now().After(deadline) {
			break
		}
	}
	if left != "" {
		t.Errorf("the older wardynd is not gone: %s", left)
	}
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

// gkCaseOld is the older-server case. An older wardynd (the newest release below the fence's floor) started on the
// database before the org's wardynd first migrated it, and the same process served throughout that migration. While it
// serves, every place write is refused; after it stops and a window passes, the write is accepted; an older writer that
// comes back is recorded and blocks moves again.
func gkCaseOld(t *testing.T, o *orgEnv, g *gkCtx) {
	g.gkNeedDrive(t)
	if g.oldErr != "" || g.oldVersion == "" || g.oldUID == "" {
		t.Fatalf("the harness staged no older wardynd ahead of the org's migration: %s", g.oldErr)
	}
	var stopForward func()
	defer func() {
		if stopForward != nil {
			stopForward()
		}
		if t.Failed() {
			for _, args := range [][]string{{"-n", o.orgNS, "get", "pods", "-o", "wide"}, {"-n", o.orgNS, "logs", "deployment/" + gkOldName, "--tail=40"}} {
				out, _ := gkKubectl(o, args...)
				t.Logf("kubectl %s:\n%s", strings.Join(args, " "), out)
			}
		}
		gkOldDown(t, o, g)
	}()

	// Across the migration: the process the script recorded on the pre-0453 database is the one running now, never
	// restarted, and the database now holds 0453.
	if g.oldMigBefore != "absent" {
		t.Fatalf("the script did not record 0453 absent before the org's wardynd started (%q)", g.oldMigBefore)
	}
	pod := gkOldPod(t, o)
	if pod.uid != g.oldUID || strconv.Itoa(pod.restarts) != g.oldRestarts {
		t.Fatalf("the older wardynd is pod uid %s with %d restarts, recorded before the migration as uid %s with %s restarts: not the same process", pod.uid, pod.restarts, g.oldUID, g.oldRestarts)
	}
	if got := strings.TrimSpace(o.kubectl(t, "-n", o.orgNS, "exec", "deploy/postgres", "--", "psql", "-U", "wardyn", "-d", "wardyn", "-qtAc",
		"SELECT count(*) FROM schema_migrations WHERE filename = '0453_drive_runner_places.sql'")); got != "1" {
		t.Fatalf("schema_migrations rows for 0453 = %q, want 1: the org's wardynd did not apply it", got)
	}
	note(t, "older wardynd %s, pod uid %s, %d restarts: started with 0453 absent, still that process now that 0453 is applied", g.oldVersion, pod.uid, pod.restarts)

	client, stop := gkForward(t, o)
	stopForward = stop
	traffic := gkStartTraffic(o, client)
	defer traffic.stop()

	// With the older server serving, the first place write after a full window of the switch being on is refused.
	gkSwitch(t, o, g, true)
	on := time.Now()
	time.Sleep(time.Until(on.Add(gkWindow)))
	a := gkPut(t, o, g, o.runsNS, nil)
	labels := gkSessionLabels(a)
	if a.code != http.StatusConflict || a.str("reason") != "drive_place_old_server" ||
		!slices.ContainsFunc(labels, func(l string) bool { return strings.HasPrefix(l, "wardynd/"+g.oldVersion+"/") }) {
		t.Fatalf("PUT place beside the older wardynd %s = %d %s, want 409 drive_place_old_server naming wardynd/%s/...", g.oldVersion, a.code, a.raw, g.oldVersion)
	}
	// The old-server 409 carries no digest, so there is no earlier digest to resend: this is a forged-digest check, that
	// nothing a body says clears an older server.
	forged := gkPut(t, o, g, o.runsNS, map[string]any{"confirm_sessions_digest": strings.Repeat("0", 64)})
	if forged.code != http.StatusConflict || forged.str("reason") != "drive_place_old_server" {
		t.Fatalf("PUT place with a forged confirm_sessions_digest = %d %s, want 409 drive_place_old_server", forged.code, forged.raw)
	}
	if places := gkPlaces(t, o); len(places) != 0 {
		t.Fatalf("places listed after two refused writes: %v", places)
	}
	note(t, "older wardynd serving: PUT place 409 drive_place_old_server naming %v, and again with a forged digest (64 zeros), no place listed", labels)

	// Stop the older server (the same process, still): the mixed traffic evidence closes, then after a window the write is accepted.
	if again := gkOldPod(t, o); again.uid != g.oldUID || strconv.Itoa(again.restarts) != g.oldRestarts {
		t.Fatalf("the older wardynd changed process before it was stopped: uid %s, %d restarts", again.uid, again.restarts)
	}
	traffic.stop()
	evidence, err := traffic.verify()
	if err != nil {
		t.Fatalf("mixed traffic: %v", err)
	}
	note(t, "mixed traffic: %s", evidence)
	stop()
	stopForward = nil
	if out, err := gkKubectl(o, "-n", o.orgNS, "scale", "deployment/"+gkOldName, "--replicas=0"); err != nil {
		t.Fatalf("scale the older wardynd to 0: %v: %s", err, out)
	}
	if out, err := gkKubectl(o, "-n", o.orgNS, "wait", "--for=delete", "pod", "-l", "app="+gkOldName, "--timeout=120s"); err != nil && !strings.Contains(out, "no matching resources") {
		t.Fatalf("wait for the older wardynd's pod to end: %v: %s", err, out)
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
	note(t, "after the older wardynd stopped and a window passed: PUT place 200")

	// The older writer comes back, with the unknown-migration break-glass set for this restart only (the database is past
	// its release). The place exists, so the org records it within one sample, and a write that moves the place is
	// refused whatever the body says. Its run traffic is not blocked in this release, so nothing is asserted about runs.
	since := time.Now().Add(-time.Second)
	if out, err := gkKubectl(o, "-n", o.orgNS, "set", "env", "deployment/"+gkOldName, "WARDYN_ALLOW_UNKNOWN_MIGRATIONS=true"); err != nil {
		t.Fatalf("set the break-glass on the older wardynd: %v: %s", err, out)
	}
	if out, err := gkKubectl(o, "-n", o.orgNS, "scale", "deployment/"+gkOldName, "--replicas=1"); err != nil {
		t.Fatalf("scale the older wardynd to 1: %v: %s", err, out)
	}
	o.kubectl(t, "-n", o.orgNS, "rollout", "status", "deployment/"+gkOldName, "--timeout=240s")
	back := gkOldPod(t, o)
	if back.uid == g.oldUID {
		t.Fatalf("the returning older wardynd has the first process's uid %s", back.uid)
	}
	// The verified instant is the pod's Ready transition as the cluster recorded it. The row is stamped when the org's
	// sample sees the session, so it follows the pod's start, and it must follow Ready by no more than 30 s.
	var seen []auditRow
	for deadline := back.ready.Add(60 * time.Second); ; time.Sleep(2 * time.Second) {
		seen = nil
		for _, r := range gkOldSeen(t, o, g, since) {
			if !r.Time.Before(back.started.Add(-2 * time.Second)) {
				seen = append(seen, r)
			}
		}
		if len(seen) > 0 || time.Now().After(deadline) {
			break
		}
	}
	if len(seen) != 1 {
		t.Fatalf("drive.place.old_client_seen rows naming the returning older wardynd (started %s, ready %s) = %d, want 1: %+v", back.started.Format(time.RFC3339), back.ready.Format(time.RFC3339), len(seen), seen)
	}
	if lag := seen[0].Time.Sub(back.ready); lag > 30*time.Second {
		t.Fatalf("the older writer was ready at %s and its row is stamped %s, %s later; the limit is 30 s", back.ready.Format(time.RFC3339), seen[0].Time.Format(time.RFC3339), lag.Round(time.Second))
	}
	moved := gkPut(t, o, g, must(t, "K6_EXTRA_RUNS_NS"), map[string]any{"confirm_sessions_digest": strings.Repeat("0", 64)})
	if moved.code != http.StatusConflict || moved.str("reason") != "drive_place_old_server" {
		t.Fatalf("PUT that moves the place with the older writer back = %d %s, want 409 drive_place_old_server", moved.code, moved.raw)
	}
	if places := gkPlaces(t, o); places[g.driveID] != o.runsNS {
		t.Fatalf("places after the refused move = %v, want the drive still in %s", places, o.runsNS)
	}
	note(t, "older writer back (pod ready %s): one drive.place.old_client_seen row naming %s stamped %s; PUT that moves the place 409 drive_place_old_server",
		back.ready.Format("15:04:05"), seen[0].Target, seen[0].Time.Format("15:04:05"))

	// Logged only: without the break-glass the older Deployment's boot is refused.
	_, _ = gkKubectl(o, "-n", o.orgNS, "scale", "deployment/"+gkOldName, "--replicas=0")
	_, _ = gkKubectl(o, "-n", o.orgNS, "wait", "--for=delete", "pod", "-l", "app="+gkOldName, "--timeout=120s")
	_, _ = gkKubectl(o, "-n", o.orgNS, "set", "env", "deployment/"+gkOldName, "WARDYN_ALLOW_UNKNOWN_MIGRATIONS-")
	_, _ = gkKubectl(o, "-n", o.orgNS, "scale", "deployment/"+gkOldName, "--replicas=1")
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Second) {
		if out, _ := gkKubectl(o, "-n", o.orgNS, "logs", "deployment/"+gkOldName, "--tail=5"); strings.Contains(strings.ToLower(out), "migration") {
			t.Logf("older wardynd without the break-glass (logged, not asserted): %s", out)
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
	if code, raw := o.api(t, g.memberToken, http.MethodGet, "/api/v1/me/drives?runner_pool_id="+pool, nil, &cat); code != http.StatusOK {
		t.Fatalf("GET /me/drives as the member = %d %s", code, raw)
	}
	i := slices.IndexFunc(cat.Drives, func(d gkMeDrive) bool { return d.ID == g.driveID })
	if i < 0 || cat.Drives[i].UnavailableReason != "" || cat.Drives[i].Target == "" || cat.Drives[i].Writable {
		t.Fatalf("the member's catalogue = %+v (unavailable %q), want the read-only drive %s mountable in pool %s", cat.Drives, cat.Unavailable, g.driveID, pool)
	}
	target := cat.Drives[i].Target
	id := gkMemberLive(t, o, g)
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
	code, raw := o.api(t, g.memberToken, http.MethodPost, "/api/v1/runs", gkRunBody(t, o, g), nil)
	var refusal map[string]any
	_ = json.Unmarshal([]byte(raw), &refusal)
	if code != http.StatusUnprocessableEntity || refusal["reason"] != "drive_not_in_pool" {
		t.Fatalf("POST /runs as the member with the kept drive and the switch off = %d %s, want 422 drive_not_in_pool", code, raw)
	}
	if msg, _ := refusal["error"].(string); !strings.Contains(msg, "drives kept on organisation runners are off") {
		t.Fatalf("POST /runs refusal with the switch off = %q, want it to say drives kept on organisation runners are off", msg)
	}
	note(t, "switch off: PUT place 403 org_runner_drives_off, place still listed, the member's POST /runs %d %v", code, refusal["error"])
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
	// older server and no pool of ours, so TestK6Org takes the runner into its own pool. The older wardynd is removed by its
	// fixed names whatever the script managed to stage, and a cleanup that fails fails the test.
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
			if code, raw := o.api(t, o.secToken, http.MethodDelete, "/api/v1/runner-pools/"+g.pool, nil, nil); code >= 300 {
				t.Errorf("delete the test pool = %d %s", code, raw)
			}
			o.poolID = ""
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
