// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// recoveryMode dispatches the recovery-set verbs (docs/design/0.9/recovery-set.md §1.1), beside
// maintenanceMode. Each verb is a maintenance mode of its own: it refuses to run with another verb or with
// any other maintenance mode, and has no env pair.
func recoveryMode(f *bootFlags) (bool, error) {
	verbs := 0
	for _, on := range []bool{*f.recoveryInventory, *f.recoveryManifest, *f.recoveryVerify, *f.recoveryRehearse} {
		if on {
			verbs++
		}
	}
	if verbs == 0 {
		return false, nil
	}
	if verbs > 1 || strings.TrimSpace(*f.rotateAgeKey) != "" || *f.rewrap || *f.rewrapPrincipalKeys ||
		*f.migrateSecrets || *f.reconcile || *f.auditSplitLegacy || *f.migrateOnly {
		return true, fmt.Errorf("refusing to run: each recovery verb (-recovery-inventory, -recovery-manifest, -recovery-verify, -recovery-rehearse) runs alone, with no other maintenance mode")
	}
	if *f.recoveryInventory {
		return true, writeRecoveryInventory(os.Stdout, f, os.Getenv)
	}
	if *f.recoveryRehearse {
		return true, withBootTransport(f, recoveryRehearseMode)
	}
	return true, recoveryManifestMode(f, *f.recoveryVerify)
}

// The deployments the inventory describes. Only Helm is told, and only by a signal the chart owns: it sets
// WARDYN_POD_MANAGED_BY from its pod's own app.kubernetes.io/managed-by label, which reads Helm
// (deploy/helm/wardyn/templates/_helpers.tpl). Never by the sandbox runner: the chart sets WARDYN_RUNNER=k8s
// only with k8s.enabled, which is off by default (deploy/helm/wardyn/values.yaml). Running in a pod proves
// nothing more, as a plain manifest or an operator also gets KUBERNETES_SERVICE_HOST. Compose and the
// managed desktop set no signal in the wardynd container: wardyn-desktop.sh exports WARDYN_MANAGED_DIR to
// Compose as a bind mount only, and a plain Compose install may use that mount for a CA bundle. Without the
// chart's signal the deployment is unknown, and every location names the Helm, Compose and desktop place.
const (
	recoveryDeployCompose = "compose"
	recoveryDeployDesktop = "desktop"
	recoveryDeployHelm    = "helm"
	recoveryDeployUnknown = "unknown"
)

// recoveryDeployUnknownNote tells the operator how to pick between the three places an unknown
// deployment's items name.
const recoveryDeployUnknownNote = "the deployment is unknown: this run did not see WARDYN_POD_MANAGED_BY=Helm (a pod of the Wardyn Helm chart), " +
	"so each location names the Helm place, the Compose place and the managed desktop place. " +
	"Use the Helm place when wardynd runs as a pod of the Wardyn Helm chart " +
	"(kubectl get pods -l app.kubernetes.io/part-of=wardyn,app.kubernetes.io/managed-by=Helm lists it), " +
	"the managed desktop place when it runs in the wardyn-desktop Compose project that deploy/desktop/wardyn-desktop.sh starts " +
	"(docker compose -p wardyn-desktop ps lists it), and the Compose place when it runs as the wardynd service of any other " +
	"deploy/compose project (docker compose ps lists it). Run inside a pod of the chart, the inventory reports Helm; " +
	"a Compose or managed desktop container sets no signal, so there it stays unknown"

// recoveryItem is one row of the set (recovery-set.md §2.1). Location names where the item lives for this
// deployment; Source names the setting, never its value; SetPath is where the item sits in the set.
type recoveryItem struct {
	Item     string `json:"item"`
	Location string `json:"location"`
	Source   string `json:"source"`
	SetPath  string `json:"set_path"`
	Note     string `json:"note"`
}

type recoveryInventoryReport struct {
	Deployment string `json:"deployment"`
	// DeploymentNote is set only when the deployment is unknown.
	DeploymentNote string         `json:"deployment_note,omitempty"`
	Items          []recoveryItem `json:"items"`
}

// recoveryWhere is where each deployment keeps the state the set copies (docs/OPERATIONS.md, "Recovery set
// by deployment"). Keys are item names.
var recoveryWhere = map[string]map[string]string{
	recoveryDeployCompose: {
		"database":    "the postgres_data volume of the ${WARDYN_NS:-wardyn}-postgres container",
		"audit_spool": "the <project>_audit volume, mounted at /data/audit",
		"recordings":  "the ${WARDYN_NS:-wardyn}-recordings volume, under the fs store only",
		"drives":      recoveryDrivesDocker,
		"keys":        "WARDYN_AGE_KEY in deploy/compose/.env; a key service is backed up separately",
	},
	recoveryDeployDesktop: {
		"database":    "the postgres_data volume of the wardyn-desktop Compose project; stop the converge job first",
		"audit_spool": "the audit volume of the wardyn-desktop project, mounted at /data/audit",
		"recordings":  "the recordings volume of the wardyn-desktop project, under the fs store only",
		"drives":      recoveryDrivesDocker,
		"keys":        "age.key stays on the device; keep WARDYN_PLATFORM_KEY_FILE if it is set",
	},
	recoveryDeployHelm: {
		"database":    "the Postgres you operate (postgres.dsn); the chart renders none",
		"audit_spool": "the persistence volume at persistence.mountPath; a /tmp emptyDir when persistence is off",
		"recordings":  "the PVC, with persistence.enabled=true (the fs store)",
		"drives":      recoveryDrivesHelm,
		"keys":        "the age-key Secret, or the key service for Vault Transit or Azure Key Vault",
	},
}

// The drive objects, in the terms of types.DriveObjectName: one per drive per resolved home, and a team
// drive's portal folders in the terms of types.DrivePortalObjectName: one per portal it is allocated to.
// The inventory reads no database, so it describes the objects and never counts them.
const (
	recoveryDriveObjectPattern = "wardyn-drive-<drive>-<home>, where <drive> is the drive's name slug or its 32-hex id"
	recoveryDrivePortalPattern = "wardyn-portal-<drive id>-<home>, where <drive id> is the drive's 32-hex id and <home> is p- and 20 hex characters"
	recoveryDrivesDocker       = "one Docker volume per drive per resolved home, each person's own home and a team drive's " +
		"one shared home, named " + recoveryDriveObjectPattern + " and labelled wardyn.managed=true; " +
		"a team drive also has one Docker volume per portal it is allocated to, named " + recoveryDrivePortalPattern +
		" and labelled the same; a host_path drive is no volume but <host_root>/<home>, a directory on its share"
	recoveryDrivesHelm = "one PVC per drive per resolved home, each person's own home and a team drive's one shared home, " +
		"named " + recoveryDriveObjectPattern + "; a k8s_pvc_static team drive also has one claim per portal it is " +
		"allocated to, named " + recoveryDrivePortalPattern + "; a snapshot per claim"
)

// recoveryDeployment names the deployment from WARDYN_POD_MANAGED_BY, the chart's signal.
func recoveryDeployment(getenv func(string) string) string {
	if getenv("WARDYN_POD_MANAGED_BY") == "Helm" {
		return recoveryDeployHelm
	}
	return recoveryDeployUnknown
}

// recoveryWhereUnknown names the three places, Helm's first, for a deployment the inventory cannot tell.
func recoveryWhereUnknown() map[string]string {
	where := map[string]string{}
	for item, helm := range recoveryWhere[recoveryDeployHelm] {
		where[item] = "Helm: " + helm + "; Compose: " + recoveryWhere[recoveryDeployCompose][item] +
			"; managed desktop: " + recoveryWhere[recoveryDeployDesktop][item]
	}
	return where
}

// writeRecoveryInventory prints the set's items as JSON. It reads resolved flags and, through getenv, the
// chart's deployment signal only: no connection is opened and no key is decrypted. The database appears as
// host, port and database name; the DSN's user, password and query parameters never leave this function,
// and neither does any key value. Only setting names appear in Source.
func writeRecoveryInventory(w io.Writer, f *bootFlags, getenv func(string) string) error {
	dep := recoveryDeployment(getenv)
	rep := recoveryInventoryReport{Deployment: dep, Items: recoveryItems(f, dep)}
	if dep == recoveryDeployUnknown {
		rep.DeploymentNote = recoveryDeployUnknownNote
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(rep)
}

func recoveryItems(f *bootFlags, dep string) []recoveryItem {
	where := recoveryWhere[dep]
	if dep == recoveryDeployUnknown {
		where = recoveryWhereUnknown()
	}
	spool := strings.TrimSpace(*f.auditSpool)
	spoolItem := recoveryItem{
		Item: "audit_spool", Location: "none: WARDYN_AUDIT_SPOOL is empty", Source: "WARDYN_AUDIT_SPOOL",
		Note: "no spool to collect",
	}
	if spool != "" {
		base := filepath.Base(spool)
		spoolItem = recoveryItem{
			Item: "audit_spool", Location: where["audit_spool"] + "; file " + spool, Source: "WARDYN_AUDIT_SPOOL",
			SetPath: "audit/" + base,
			Note:    "with the " + base + ".consumed and " + base + ".quarantine sidecars at audit/; each may be absent",
		}
	}
	return []recoveryItem{
		{
			Item: "database", Location: where["database"] + "; " + dsnDisplay(*f.dsn), Source: "WARDYN_PG_DSN",
			Note: "the pg_dump or provider snapshot, kept outside the set; identified by its audit head",
		},
		spoolItem,
		recordingsItem(f, where),
		{
			Item: "drives", Location: where["drives"], Source: "user_drives and user_drive_grants in the database",
			SetPath: "drives/<drive id>/<home>/",
			Note: "back up every object the location names: one per drive per resolved home, each person's own home and " +
				"a team drive's one shared home, and one more per portal a team drive is allocated to. A docker_volume, " +
				"k8s_pvc or k8s_pvc_static drive's object is named " + recoveryDriveObjectPattern + ", and a portal's folder " +
				recoveryDrivePortalPattern + "; a host_path drive's is <host_root>/<home>, a directory on its share. " +
				"The inventory reads no database, so it lists no drive and gives no count",
		},
		{
			Item: "mac_disk_images", Source: "user_drives (backend mac_disk) and its home_runner_id, in the database",
			Location: "only when a drive has the mac_disk backend: the Mac named by home_runner_id, in macos-vm.noindex/drives/ " +
				"under the runner login's Application Support/Wardyn; one image, the drive object name with .img, per drive and home",
			SetPath: "drives/<drive id>/<home>/",
			Note: "the image is the drive's bytes and is on that Mac only, outside the database and every volume above; " +
				"quiesce its writers and keep it sparse; a rehearsal keeps the image in the scratch set, and only a real recovery restores it, on the Mac that was its home",
		},
		{
			Item: "keys", Location: where["keys"], Source: keySources(f),
			Note: "never in the set; the manifest holds fingerprints and row counts only",
		},
		{
			Item: "manifest", Location: "<set>/manifest.json", Source: "wardynd -recovery-manifest",
			SetPath: "manifest.json",
			Note:    "written once with mode 0600; never overwritten",
		},
	}
}

func recordingsItem(f *bootFlags, where map[string]string) recoveryItem {
	it := recoveryItem{Item: "recordings", Source: "WARDYN_RECORDING_STORE=" + *f.recordingSel}
	switch *f.recordingSel {
	case "fs":
		it.Location = where["recordings"] + "; directory " + *f.recordingDir
		it.SetPath = "recordings/"
		it.Note = "the fs store's directory tree"
	case "pg":
		it.Location = "in the database (recording store pg)"
		it.Note = "collected with the database; no set path"
	default:
		it.Location = "none (recording store " + *f.recordingSel + ")"
		it.Note = "no recordings to collect"
	}
	return it
}

// keySources names the settings that hold key material, by name only.
func keySources(f *bootFlags) string {
	names := []string{"WARDYN_AGE_KEY"}
	if strings.TrimSpace(*f.platformKeyFile) != "" {
		names = append(names, "WARDYN_PLATFORM_KEY_FILE")
	}
	if kek := *f.vault.kek; kek != "" && kek != "local" {
		names = append(names, "WARDYN_KEK="+kek)
	}
	return strings.Join(names, ", ")
}

// dsnDisplay is the host, port and database of a DSN, which is all the set and the inventory may name.
// A DSN that does not parse is reported as such, and its error text is never printed: a parse error can
// echo the DSN.
func dsnDisplay(dsn string) string {
	if strings.TrimSpace(dsn) == "" {
		return "WARDYN_PG_DSN is unset"
	}
	cfg, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return "WARDYN_PG_DSN does not parse"
	}
	return net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))) + "/" + cfg.Database
}
