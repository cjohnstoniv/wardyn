// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/secretstoretest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// recoveryFlagsFor is the bootFlags a `wardynd -recovery-inventory` run resolves for one deployment, with
// every knob the inventory reads set. Tests build it by hand: parseBootFlags reads the process flags.
func recoveryFlagsFor(runner, dsn, spool, recording string) *bootFlags {
	s := func(v string) *string { return &v }
	b := func(v bool) *bool { return &v }
	return &bootFlags{
		dsn:                 s(dsn),
		runnerSel:           s(runner),
		auditSpool:          s(spool),
		auditSinks:          s(""),
		recordingSel:        s(recording),
		recordingDir:        s("/data/recordings"),
		ageKey:              s(""),
		platformKeyFile:     s(""),
		vault:               vaultFlags{kek: s("local")},
		rotateAgeKey:        s(""),
		rewrap:              b(false),
		rewrapPrincipalKeys: b(false),
		migrateSecrets:      b(false),
		reconcile:           b(false),
		auditSplitLegacy:    b(false),
		migrateOnly:         b(false),
		recoveryInventory:   b(true),
		recoveryManifest:    b(false),
		recoveryVerify:      b(false),
		recoveryRehearse:    b(false),
		recoverySet:         s(""),
		refuseWritableCA:    b(false),
	}
}

// envOf stands in for os.Getenv with the variables given and nothing else.
func envOf(kv ...string) func(string) string {
	env := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		env[kv[i]] = kv[i+1]
	}
	return func(k string) string { return env[k] }
}

// The environments the inventory sees: a pod of the Helm chart, a pod the chart did not make, an ordinary
// Compose container, and a shell that exported WARDYN_MANAGED_DIR, which the desktop wrapper and a plain
// Compose install with a CA bundle both do. Only the chart's pod carries a signal.
var (
	envManagedDir = envOf("WARDYN_MANAGED_DIR", "/etc/wardyn")
	envChartPod   = envOf("KUBERNETES_SERVICE_HOST", "10.96.0.1", "WARDYN_POD_MANAGED_BY", "Helm")
	envOtherPod   = envOf("KUBERNETES_SERVICE_HOST", "10.96.0.1")
	envCompose    = envOf("WARDYN_RUNNER", "docker", "WARDYN_AUDIT_SPOOL", "/data/audit/audit-spool.jsonl")
	envNoSignal   = envOf()
	envOtherOwner = envOf("KUBERNETES_SERVICE_HOST", "10.96.0.1", "WARDYN_POD_MANAGED_BY", "kustomize")
)

// inventoryJSON runs the inventory for one deployment and returns its decoded report.
func inventoryJSON(t *testing.T, f *bootFlags, getenv func(string) string) recoveryInventoryReport {
	t.Helper()
	var buf bytes.Buffer
	if err := writeRecoveryInventory(&buf, f, getenv); err != nil {
		t.Fatalf("inventory: %v", err)
	}
	var rep recoveryInventoryReport
	if err := json.Unmarshal(buf.Bytes(), &rep); err != nil {
		t.Fatalf("inventory is not JSON: %v\n%s", err, buf.String())
	}
	return rep
}

func TestRecoveryInventory_ListsEveryItemWithALocation(t *testing.T) {
	const dsn = "postgres://wardyn@db.internal:5432/wardyn?sslmode=disable"
	cases := []struct {
		name, runner string
		env          func(string) string
		deployment   string
	}{
		{"no signal", "docker", envNoSignal, recoveryDeployUnknown},
		{"compose container", "docker", envCompose, recoveryDeployUnknown},
		{"managed directory exported", "docker", envManagedDir, recoveryDeployUnknown},
		{"chart pod", "docker", envChartPod, recoveryDeployHelm},
		{"chart pod with the kubernetes runner", "k8s", envChartPod, recoveryDeployHelm},
		{"pod the chart did not make", "k8s", envOtherPod, recoveryDeployUnknown},
		{"pod managed by something else", "docker", envOtherOwner, recoveryDeployUnknown},
		{"kubernetes runner outside a pod", "k8s", envNoSignal, recoveryDeployUnknown},
	}
	wantItems := []string{"database", "audit_spool", "recordings", "drives", "mac_disk_images", "keys", "manifest"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := inventoryJSON(t, recoveryFlagsFor(tc.runner, dsn, "/data/audit/audit-spool.jsonl", "fs"), tc.env)
			if rep.Deployment != tc.deployment {
				t.Fatalf("deployment = %q, want %q", rep.Deployment, tc.deployment)
			}
			if len(rep.Items) != len(wantItems) {
				t.Fatalf("%d items, want %d: %+v", len(rep.Items), len(wantItems), rep.Items)
			}
			for i, it := range rep.Items {
				if it.Item != wantItems[i] {
					t.Errorf("item %d = %q, want %q", i, it.Item, wantItems[i])
				}
				if strings.TrimSpace(it.Location) == "" {
					t.Errorf("item %q has no location", it.Item)
				}
			}
		})
	}
}

// TestRecoveryInventory_NamesTheMacDiskImages: a drive's disk image kept on a Mac is in none of the volumes the
// other items name, so every deployment's inventory lists it as a conditional source, with the Mac that owns
// it, the image and the directory it joins in the set. Mutation: drop the item and the list below is short.
func TestRecoveryInventory_NamesTheMacDiskImages(t *testing.T) {
	for _, runner := range []string{"docker", "k8s"} {
		rep := inventoryJSON(t, recoveryFlagsFor(runner, "postgres://wardyn@db.internal/wardyn", "", "off"), envNoSignal)
		var got *recoveryItem
		for i := range rep.Items {
			if rep.Items[i].Item == "mac_disk_images" {
				got = &rep.Items[i]
			}
		}
		if got == nil {
			t.Fatalf("%s: no mac_disk_images item: %+v", runner, rep.Items)
		}
		for _, want := range []string{"mac_disk", "home_runner_id", "macos-vm.noindex/drives/", ".img"} {
			if !strings.Contains(got.Location+got.Source, want) {
				t.Errorf("%s: mac_disk_images never names %q: %+v", runner, want, *got)
			}
		}
		if got.SetPath != "drives/<drive id>/<home>/" {
			t.Errorf("%s: mac_disk_images set path = %q, want the drive's own directory", runner, got.SetPath)
		}
	}
}

// TestRecoveryInventory_HelmWithoutTheKubernetesRunner: the chart's default leaves k8s.enabled off, so the
// runner says nothing about the deployment. A pod carrying the chart's signal is Helm, and no Compose place
// appears anywhere. Mutation: tell Helm from the runner again, and this run is no longer Helm.
func TestRecoveryInventory_HelmWithoutTheKubernetesRunner(t *testing.T) {
	f := recoveryFlagsFor("docker", "postgres://wardyn@db.internal:5432/wardyn", "/tmp/audit-spool.jsonl", "off")
	var buf bytes.Buffer
	if err := writeRecoveryInventory(&buf, f, envChartPod); err != nil {
		t.Fatal(err)
	}
	var rep recoveryInventoryReport
	if err := json.Unmarshal(buf.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Deployment != recoveryDeployHelm || rep.DeploymentNote != "" {
		t.Fatalf("deployment = %q (note %q), want helm with no note", rep.Deployment, rep.DeploymentNote)
	}
	for _, composeOnly := range []string{"postgres_data", "deploy/compose", "Docker volume", "_audit volume", "WARDYN_NS", "Compose", "compose"} {
		if strings.Contains(buf.String(), composeOnly) {
			t.Errorf("a Helm inventory names %q, a Compose place:\n%s", composeOnly, buf.String())
		}
	}
}

// TestRecoveryInventory_UnknownDeploymentNamesBothPlaces: without the chart's signal the inventory does not
// guess, in an ordinary Compose container, with the managed directory exported, or in a pod the chart did not
// make. Each place-bound item names the Helm, the Compose and the managed desktop place, and the note says how
// to tell them apart and never promises one answer inside a Compose or desktop container. Mutation: take Helm
// from KUBERNETES_SERVICE_HOST, or the desktop from WARDYN_MANAGED_DIR, again, and a case here is no longer
// unknown.
func TestRecoveryInventory_UnknownDeploymentNamesBothPlaces(t *testing.T) {
	for name, env := range map[string]func(string) string{
		"compose container": envCompose, "managed directory exported": envManagedDir, "pod the chart did not make": envOtherPod,
	} {
		rep := inventoryJSON(t, recoveryFlagsFor("docker", "postgres://wardyn@db.internal/wardyn", "/data/audit/audit-spool.jsonl", "fs"), env)
		if rep.Deployment != recoveryDeployUnknown {
			t.Fatalf("%s: deployment = %q, want unknown", name, rep.Deployment)
		}
		checkUnknownNamesBothPlaces(t, name, rep)
	}
}

func checkUnknownNamesBothPlaces(t *testing.T, name string, rep recoveryInventoryReport) {
	t.Helper()
	for _, want := range []string{"kubectl get pods -l app.kubernetes.io/part-of=wardyn,app.kubernetes.io/managed-by=Helm",
		"docker compose -p wardyn-desktop ps", "docker compose ps", "Helm place", "Compose place", "managed desktop place",
		"a Compose or managed desktop container sets no signal, so there it stays unknown"} {
		if !strings.Contains(rep.DeploymentNote, want) {
			t.Errorf("%s: the deployment note never says %q: %q", name, want, rep.DeploymentNote)
		}
	}
	if strings.Contains(rep.DeploymentNote, "one answer") {
		t.Errorf("%s: the note promises one answer, which a Compose or desktop container never gives: %q", name, rep.DeploymentNote)
	}
	for _, it := range rep.Items {
		helm, ok := recoveryWhere[recoveryDeployHelm][it.Item]
		if !ok {
			continue
		}
		compose, desktop := recoveryWhere[recoveryDeployCompose][it.Item], recoveryWhere[recoveryDeployDesktop][it.Item]
		if !strings.Contains(it.Location, "Helm: "+helm) || !strings.Contains(it.Location, "Compose: "+compose) ||
			!strings.Contains(it.Location, "managed desktop: "+desktop) {
			t.Errorf("%s: %s: location %q does not name the Helm, the Compose and the managed desktop place", name, it.Item, it.Location)
		}
	}
}

// TestRecoveryInventory_DrivesNameEveryObjectTheSameWay: the inventory reads no database, so the drives item
// describes the objects instead of listing them. Its location and note give the same rule, one object per
// drive per resolved home with a team drive's shared home once, and the pattern types.DriveObjectName mints;
// neither gives a count. The examples check the rule against the names DriveObjectName gives: a person with
// two drives, a drive with two homes, and a team drive whose two members share one home.
func TestRecoveryInventory_DrivesNameEveryObjectTheSameWay(t *testing.T) {
	projects := types.UserDrive{ID: uuid.New(), Name: "Projects", Backend: types.DriveBackendDockerVolume}
	scratch := types.UserDrive{ID: uuid.New(), Name: "Scratch", Backend: types.DriveBackendK8sPVC, ObjectScheme: types.DriveObjectSchemeID}
	team := types.UserDrive{ID: uuid.New(), Name: "Team", Backend: types.DriveBackendDockerVolume}
	share := types.UserDrive{ID: uuid.New(), Name: "Share", Backend: types.DriveBackendHostPath, HostRoot: "/srv/share"}
	home := func(d types.UserDrive, subject string) string {
		h, err := types.DriveHomeName(d, subject, "")
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	type object struct {
		drive types.UserDrive
		home  string
	}
	examples := []struct {
		name    string
		objects []object
		want    int
	}{
		{"a person with two drives", []object{{projects, home(projects, "ana@example.com")}, {scratch, home(scratch, "ana@example.com")}}, 2},
		{"a drive with two homes", []object{{projects, home(projects, "ana@example.com")}, {projects, home(projects, "bo@example.com")}}, 2},
		{"a team drive's shared home", []object{{team, types.DriveTeamHome(team)}, {team, types.DriveTeamHome(team)}}, 1},
	}
	for _, ex := range examples {
		names := map[string]bool{}
		for _, o := range ex.objects {
			name := types.DriveObjectName(o.drive, o.home)
			drive := types.DriveSlug(o.drive.Name)
			if o.drive.ObjectScheme == types.DriveObjectSchemeID {
				drive = types.DriveObjectID(o.drive.ID)
			}
			if want := "wardyn-drive-" + drive + "-" + o.home; name != want {
				t.Errorf("%s: DriveObjectName = %q, but the inventory's pattern gives %q", ex.name, name, want)
			}
			names[name] = true
		}
		if len(names) != ex.want {
			t.Errorf("%s: %d objects, want %d (one per drive per resolved home)", ex.name, len(names), ex.want)
		}
	}
	if got, want := types.DriveObjectName(share, "d-1"), "/srv/share/d-1"; got != want {
		t.Errorf("host_path object = %q, want %q (<host_root>/<home>)", got, want)
	}
	for _, env := range []func(string) string{envNoSignal, envChartPod} {
		rep := inventoryJSON(t, recoveryFlagsFor("docker", "postgres://db/x", "", "off"), env)
		var drives recoveryItem
		for _, it := range rep.Items {
			if it.Item == "drives" {
				drives = it
			}
		}
		for _, text := range []string{drives.Location, drives.Note} {
			for _, want := range []string{"per drive per resolved home", "a team drive's one shared home", "wardyn-drive-<drive>-<home>", "slug", "32-hex id",
				"per portal", "wardyn-portal-<drive id>-<home>", "p- and 20 hex characters"} {
				if !strings.Contains(text, want) {
					t.Errorf("%s: drives text %q never says %q", rep.Deployment, text, want)
				}
			}
			if strings.Contains(text, "per person") || strings.ContainsAny(strings.NewReplacer("32-hex", "", "20 hex", "", "k8s", "").Replace(text), "0123456789") {
				t.Errorf("%s: drives text %q counts objects or counts per person", rep.Deployment, text)
			}
		}
		// A host_path drive is the one backend whose object Wardyn does not name: the note says so, and so does
		// every location that can hold one (Docker only).
		for _, want := range []string{"A docker_volume, k8s_pvc or k8s_pvc_static drive's object is named wardyn-drive-<drive>-<home>",
			"a host_path drive's is <host_root>/<home>, a directory on its share"} {
			if !strings.Contains(drives.Note, want) {
				t.Errorf("%s: drives note %q never says %q", rep.Deployment, drives.Note, want)
			}
		}
		if hostPath := strings.Contains(drives.Location, "a host_path drive is no volume but <host_root>/<home>"); hostPath != (rep.Deployment == recoveryDeployUnknown) {
			t.Errorf("%s: drives location %q names the host_path exception %v, want it only where a Docker place is named", rep.Deployment, drives.Location, hostPath)
		}
	}
}

func TestRecoveryInventory_SpoolAndRecordingsFollowTheResolvedFlags(t *testing.T) {
	f := recoveryFlagsFor("docker", "postgres://wardyn@db.internal/wardyn", "", "off")
	rep := inventoryJSON(t, f, envNoSignal)
	if got := rep.Items[1]; got.Item != "audit_spool" || !strings.HasPrefix(got.Location, "none") {
		t.Errorf("empty WARDYN_AUDIT_SPOOL: audit_spool = %+v, want none", got)
	}
	if got := rep.Items[2]; got.Item != "recordings" || !strings.HasPrefix(got.Location, "none") {
		t.Errorf("recording store off: recordings = %+v, want none", got)
	}
	f = recoveryFlagsFor("docker", "postgres://wardyn@db.internal/wardyn", "/data/audit/audit-spool.jsonl", "fs")
	rep = inventoryJSON(t, f, envNoSignal)
	if got := rep.Items[1].SetPath; got != "audit/audit-spool.jsonl" {
		t.Errorf("audit_spool set path = %q, want audit/audit-spool.jsonl", got)
	}
	if got := rep.Items[2].SetPath; got != "recordings/" {
		t.Errorf("fs recordings set path = %q, want recordings/", got)
	}
}

// TestRecoveryInventory_NeverPrintsASecretValue puts canaries where a secret would be: the age key, the
// DSN password and a sink token. None may reach the report. Mutation: make dsnDisplay return the DSN as
// given, and the DSN canary appears in the output.
func TestRecoveryInventory_NeverPrintsASecretValue(t *testing.T) {
	const (
		agePayload = "AGE-SECRET-KEY-1CANARYAGEKEYVALUEDONOTPRINT"
		dsnPass    = "dsnpwCANARYdsnpw"
		sinkToken  = "sinktokenCANARY"
	)
	dsn := "postgres://wardyn:" + dsnPass + "@db.internal:5432/wardyn?sslmode=disable&application_name=" + sinkToken
	f := recoveryFlagsFor("k8s", dsn, "/data/audit/audit-spool.jsonl", "pg")
	*f.ageKey = agePayload
	*f.auditSinks = "https://sink.example/ingest?token=" + sinkToken
	var buf bytes.Buffer
	if err := writeRecoveryInventory(&buf, f, envChartPod); err != nil {
		t.Fatalf("inventory: %v", err)
	}
	for _, canary := range []string{agePayload, dsnPass, sinkToken} {
		if strings.Contains(buf.String(), canary) {
			t.Fatalf("inventory printed a secret value (%q):\n%s", canary, buf.String())
		}
	}
	if !strings.Contains(buf.String(), "db.internal:5432/wardyn") {
		t.Errorf("inventory did not name the database host, port and name:\n%s", buf.String())
	}
}

// TestRecoveryInventory_OpensNoConnection points the database at a port nothing listens on: an inventory
// that dialled it would fail, so exit 0 proves it does not.
func TestRecoveryInventory_OpensNoConnection(t *testing.T) {
	f := recoveryFlagsFor("docker", "postgres://wardyn:x@127.0.0.1:1/wardyn?sslmode=disable", "/data/audit/audit-spool.jsonl", "fs")
	ran, err := recoveryMode(f)
	if !ran || err != nil {
		t.Fatalf("recoveryMode(-recovery-inventory) = ran %v, err %v; want ran and no error", ran, err)
	}
}

func TestRecoveryMode_RefusesACombinedMaintenanceMode(t *testing.T) {
	f := recoveryFlagsFor("docker", "postgres://wardyn@127.0.0.1:1/wardyn", "", "pg")
	*f.reconcile = true
	ran, err := recoveryMode(f)
	if !ran || err == nil {
		t.Fatalf("recovery verb with -reconcile: ran %v, err %v; want a refusal", ran, err)
	}
}

// A secret that spells a report enum is redacted where it can appear, in a check's free text, and never
// rewrites the verdict or a result: a database password "pass" still reads as a passing rehearsal.
func TestRehearsalReport_ScrubsFreeTextNotTheVerdict(t *testing.T) {
	rep := &rehearseReport{SetID: "set-1", Verdict: resultPass, Checks: []rehearseCheck{
		{Name: "pairing", Result: resultPass, Detail: "dialled postgres://u:pass@db/x", Failing: []string{"pass in a row reference"}},
	}}
	var out bytes.Buffer
	if err := writeReport(&out, rep, scrubber{"pass"}); err != nil {
		t.Fatalf("a passing report: %v", err)
	}
	var got rehearseReport
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if got.Verdict != resultPass || got.Checks[0].Result != resultPass {
		t.Fatalf("an enum was scrubbed: %s", out.String())
	}
	if strings.Contains(got.Checks[0].Detail, "pass") || strings.Contains(got.Checks[0].Failing[0], "pass") {
		t.Fatalf("the secret survived in free text: %s", out.String())
	}
	if rep.Checks[0].Detail != "dialled postgres://u:pass@db/x" {
		t.Fatal("writeReport rewrote the caller's report")
	}
}

// The manifest names the platform key's recipient and every key-service mount and key name that is set,
// never a secret: a set taken under a second key, or under Transit, says which keys a restore needs.
func TestRecoveryManifest_KeysNameThePlatformRecipientAndKeyNames(t *testing.T) {
	ageID, _ := age.GenerateHybridIdentity()
	platform, _ := age.GenerateHybridIdentity()
	path := filepath.Join(t.TempDir(), "platform.key")
	if err := os.WriteFile(path, []byte(platform.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := func(v string) *string { return &v }
	f := recoveryFlagsFor("docker", "postgres://db/x", "", "local")
	f.ageKey, f.platformKeyFile = s(ageID.String()), s(path)
	f.vault.transitMount, f.vault.transitKey, f.vault.transitKeyPlatform = s("transit"), s("wardyn-kek"), s("")
	f.azure.kekKey = s("")
	in := manifestSourcesOf(f, "/sets/1")
	k, err := recoveryKeyFingerprints(in)
	if err != nil {
		t.Fatal(err)
	}
	if k.PlatformRecipient != platform.Recipient().String() || k.AgeRecipient != ageID.Recipient().String() {
		t.Fatalf("recipients = %q %q", k.AgeRecipient, k.PlatformRecipient)
	}
	want := map[string]string{"WARDYN_VAULT_TRANSIT_KEY": "wardyn-kek", "WARDYN_VAULT_TRANSIT_MOUNT": "transit"}
	if !maps.Equal(k.KEKKeys, want) {
		t.Fatalf("kek_keys = %v, want %v", k.KEKKeys, want)
	}
	raw, _ := json.Marshal(k)
	if strings.Contains(string(raw), "AGE-SECRET-KEY") {
		t.Fatalf("a secret key reached the manifest: %s", raw)
	}
	f.vault.transitKey = s("")
	if names := kekKeyNames(f); names != nil {
		t.Fatalf("the Transit mount's default is named with no Transit key: %v", names)
	}
}

// A rehearsal run with the right age key and a different valid platform key file reports the fingerprint
// mismatch, and a manifest that predates the platform recipient skips the comparison.
func TestCheckFingerprint_PlatformRecipient(t *testing.T) {
	ageID, platform, other := mustAgeIdentity(t), mustAgeIdentity(t), mustAgeIdentity(t)
	set := rehearseSet{AgeRecipient: ageID.Recipient().String(), PlatformRecipient: platform.Recipient().String()}
	for _, c := range []struct {
		name     string
		set      rehearseSet
		platform string
		want     string
	}{
		{"same platform key", set, platform.Recipient().String(), ""},
		{"different platform key", set, other.Recipient().String(), "WARDYN_PLATFORM_KEY_FILE"},
		{"platform file unset here", set, "", "WARDYN_PLATFORM_KEY_FILE"},
		{"manifest without a platform recipient", rehearseSet{AgeRecipient: set.AgeRecipient}, other.Recipient().String(), ""},
	} {
		got := checkFingerprint(c.set, ageID, c.platform, "")
		switch {
		case c.want == "" && got != nil:
			t.Errorf("%s: got %+v, want no check", c.name, got)
		case c.want != "" && (got == nil || got.Name != "key fingerprint" || got.Result != resultFail || !strings.Contains(got.Detail, c.want)):
			t.Errorf("%s: got %+v, want a failing key fingerprint naming %s", c.name, got, c.want)
		}
	}
	if got := checkFingerprint(set, other, platform.Recipient().String(), ""); got == nil || !strings.Contains(got.Detail, "WARDYN_AGE_KEY") {
		t.Errorf("a different age key is reported first: %+v", got)
	}
	// With no age key here, a manifest that recorded an age recipient is reported, and one that did not is not.
	if got := checkFingerprint(set, nil, platform.Recipient().String(), ""); got == nil || got.Result != resultFail || !strings.Contains(got.Detail, "WARDYN_AGE_KEY") {
		t.Errorf("a missing age key is reported: %+v", got)
	}
	if got := checkFingerprint(rehearseSet{PlatformRecipient: set.PlatformRecipient}, nil, platform.Recipient().String(), ""); got != nil {
		t.Errorf("a manifest without an age recipient and no age key here: got %+v, want no check", got)
	}
}

// Under fips140=only the manifest refuses an age key of either kind with the store's own reason, and names no key.
func TestRecoveryManifest_AgeKeyRefusedUnderFIPSOnly(t *testing.T) {
	if !secretstoretest.UnderFIPSOnly(t) {
		return
	}
	// Built from parts: nothing can generate a key in this mode, and a refused one is never parsed.
	for _, key := range []string{"AGE-SECRET-KEY-PQ-1NOTAKEY", "AGE-SECRET-KEY-1NOTAKEY"} {
		for _, in := range []manifestSources{{AgeKey: key}, {PlatformKeyFile: "/nonexistent"}} {
			_, err := recoveryKeyFingerprints(in)
			if !errors.Is(err, kek.ErrAgeKeyFIPSOnly) || strings.Contains(err.Error(), "NOTAKEY") {
				t.Fatalf("recoveryKeyFingerprints = %v, want ErrAgeKeyFIPSOnly without the key", err)
			}
		}
	}
}

