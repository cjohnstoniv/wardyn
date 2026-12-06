#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-claims-match-code.sh — daemon-free, network-free assertions that what
# Wardyn SAYS matches what it DOES. #209 (lane 2a) cut this script down from 34
# `grep -q` checks (C1-C9) to the ones that either compare two files no other
# test watches, or drive a shell function against a stub (a behaviour a `grep`
# cannot pin). What that pass did with each original check:
#
#   KEPT here, unchanged:
#     C3   docs/VERIFY.md's verification commands stay parameterised on
#          $WARDYN_VERSION, never a hard-coded release number.
#     C6   RELEASING.md's required-status-checks `contexts` cover `notices`
#          and every one of ci.yml's `trivy (<image>)` jobs (F121).
#     C7   VERIFY.md/THREAT-MODEL/OPERATIONS.md each match the code or
#          compose file they describe (F091/F155).
#     C8a  docs/ci/github-actions.yml and azure-pipelines.yml pin the wardyn
#          checkout they EXECUTE at the shipped version (F007, security: an
#          unpinned pin runs tip-of-default-branch shell in a secret-bearing
#          job).
#     C8c  docs/OPERATIONS.md's migrator/app-role rationale names every
#          migration that needs pre-existing-object ownership (F034).
#     C8h  the newest CHANGELOG split-role upgrade bullet names every table a
#          migration since the last release creates (R2-0008/R2-0079).
#     C9   every fenced "helm install wardyn" recipe across the front-door
#          docs carries an age-key source and, with k8s.enabled=true, a
#          runs-namespace choice (X1a-F1/X1c-F1).
#     R-02 every internal/runner/k8s `.List(` and `.Watch(` call has its verb
#          on both charts' runs Roles (wardyn, wardyn-runnerd), every subresource
#          call (pod logs, ephemeral containers, exec) has its verbs there too,
#          and neither Role reads secrets — the one thing a fake-clientset k8s
#          test can never catch.
#     R-02c the server chart's runs Role grants exactly runAddressAccess
#          (internal/runner/k8s/agentsandbox_keep.go) on services and
#          endpointslices, and runnerd's grants neither.
#
#   MOVED to scripts/test-up-probes.sh (they drive a scripts/up.sh function
#   against a stub — behavioural tests that belong beside that file's other
#   up.sh extractions, not prose greps):
#     C1   wardynd_probe() reports the probe container's own failure instead
#          of discarding its stderr (perf2-C3).
#     C4   up.sh's cosign_verify() pins the certificate identity and checks
#          the SBOM attestation before up.sh claims an image is signed
#          (F005/F100) — security: that binary then runs ON THE HOST.
#     C5   no service the pull-first block retags to :local is rebuilt
#          unconditionally afterwards (F099).
#
#   REMOVED (prose-only pins with no derived fact behind them, and no Go guard
#   under cmd/wardynd/*_test.go covering the same fact either — see PR #952
#   and its follow-up for the per-check search): C2 (WARDYN_SUBSCRIPTION_TOKEN
#   doc wording), C8b (release-asset doc enumeration), C8d (README hero /
#   TRY-IT.md), C8e (SSH.md recipe), C8f (POLICIES.md fenced examples), C8g
#   (DESKTOP.md Podman socket).
#
# Run (no docker, no network, no writes outside mktemp):
#   bash scripts/test-claims-match-code.sh
#
# Wired into `make test-scripts`.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

fail() { echo "test-claims-match-code: FAIL: $*" >&2; exit 1; }
pass() { echo "PASS  $*"; }

WORK="$(mktemp -d)"; trap 'rm -rf "${WORK}"' EXIT

# ── C3: docs/VERIFY.md stays parameterised on $WARDYN_VERSION ───────────────
#
# Every command in it resolves the version from step 0's $WARDYN_VERSION, which
# is why RELEASING.md step 1b lists four files to bump and NOT this one. A
# literal version pasted into one of these lines is invisible at review time and
# verifies the wrong release for everyone who follows the doc afterwards.
VERIFY="${ROOT}/docs/VERIFY.md"
hardcoded="$(grep -nE 'ghcr\.io|helm (install|pull)|gh release' "${VERIFY}" \
             | grep -vE 'WARDYN_VERSION=' \
             | grep -E '[0-9]+\.[0-9]+\.[0-9]+' || true)"
[ -z "${hardcoded}" ] || {
  printf '%s\n' "${hardcoded}" >&2
  fail "docs/VERIFY.md hard-codes a release version in a verification command — every one of them is parameterised on \$WARDYN_VERSION and must stay that way (RELEASING.md step 1b; research-1:c2)"
}
grep -q 'WARDYN_VERSION' "${VERIFY}" \
  || fail "docs/VERIFY.md no longer references \$WARDYN_VERSION at all — the parameterisation this guard protects is gone"
pass "C3 docs/VERIFY.md verification commands stay parameterised on \$WARDYN_VERSION"

# ── C6: the documented branch protection covers the gates it calls gates ────
#
# main's required contexts were `build`, `ui`, `dco` and the five `gates (…)`
# cells — and nothing else. `notices` (the copyleft / unreviewed-dependency
# gate, which RELEASING.md bolds) and `trivy` (the only CVE scan of the five
# images a release publishes) both report on every PR and neither blocked a
# merge. Branch protection is a GitHub-side setting no test can read offline;
# what IS checkable is that the command RELEASING.md tells the maintainer to run
# would set them, and that it stays in step with ci.yml's matrix.
RELEASING="${ROOT}/RELEASING.md"
CI_YML="${ROOT}/.github/workflows/ci.yml"
contexts="$(awk '/"contexts": \[/{f=1} f{print} f&&/\]/{exit}' "${RELEASING}")"
[ -n "${contexts}" ] || fail "RELEASING.md no longer carries a required_status_checks \"contexts\" array — the one place the merge gate is written down (F121)"
trivy_cells="$(grep -oE '^[[:space:]]+name: trivy \([a-z0-9-]+\)$' "${CI_YML}" \
               | sed -E 's/.*\(([a-z0-9-]+)\)$/\1/' | sort -u || true)"
[ -n "${trivy_cells}" ] || fail "could not derive ci.yml's trivy jobs — this guard would compare against an empty list"
for want in notices; do
  grep -qF "\"${want}\"" <<<"${contexts}" \
    || fail "RELEASING.md's required contexts omit '${want}' — the copyleft / unreviewed-dependency gate merges red (F121)"
done
for cell in ${trivy_cells}; do
  grep -qF "\"trivy (${cell})\"" <<<"${contexts}" \
    || fail "RELEASING.md's required contexts omit 'trivy (${cell})' — ci.yml scans that image and branch protection would let it merge red. Each trivy job reports its own context (F121)"
done
pass "C6 RELEASING.md's required contexts cover notices + every ci.yml trivy job"

# ── C7: three doc claims, each checked against the thing it describes ──────
COMPOSE_YAML="${ROOT}/deploy/compose/docker-compose.yaml"

# F091 — "the images are pulled by `docker compose pull`" was true of three of
# them: everything else sits behind the build-only profile. The service list is
# derived from the compose file, so a profile change lands here.
buildonly="$(awk '/^  [a-z0-9-]+:/{svc=$1; sub(":","",svc)} /profiles: \["build-only"\]/{print svc}' "${COMPOSE_YAML}" | sort -u || true)"
[ -n "${buildonly}" ] || fail "no build-only services found in ${COMPOSE_YAML} — this guard would check nothing"
for doc in "${ROOT}/docs/VERIFY.md" "${ROOT}/threatmodel/THREAT-MODEL.md"; do
  grep -q 'default-profile\|DEFAULT-PROFILE' "${doc}" \
    || fail "${doc#"${ROOT}/"} says the images are pulled by \`docker compose pull\` without saying that only the DEFAULT-PROFILE services are — $(printf '%s ' ${buildonly})sit behind the build-only profile and arrive at the first run instead (F091)"
done

# F155 — the second-user recipe is a security boundary recipe, and the two
# loopback services that flank it carry a published password and no auth at
# all. Both facts are read out of the compose file, password literal included.
pg_pw="$(awk '/^  postgres:/{f=1} f&&/^  [a-z]/&&!/^  postgres:/{f=0} f&&/POSTGRES_PASSWORD:/{print $2;exit}' "${COMPOSE_YAML}")"
[ -n "${pg_pw}" ] || fail "could not read POSTGRES_PASSWORD out of ${COMPOSE_YAML}"
second_user="$(awk '/^## Second user, same host/{f=1;next} f&&/^## /{f=0} f' "${ROOT}/docs/OPERATIONS.md")"
[ -n "${second_user}" ] || fail "docs/OPERATIONS.md has no 'Second user, same host' section — C7's F155 half is pointing at nothing"
grep -qF "${pg_pw}" <<<"${second_user}" \
  || fail "docs/OPERATIONS.md's 'Second user, same host' recipe never mentions that Postgres publishes on loopback with the PUBLISHED literal password '${pg_pw}' — the second person psql's straight past every admin/member control the section is about (F155)"
grep -qi 'registry' <<<"${second_user}" \
  || fail "docs/OPERATIONS.md's 'Second user, same host' recipe never mentions the unauthenticated loopback registry — any local user can push a layer a later envbuild run executes (F155)"
pass "C7 VERIFY.md/THREAT-MODEL/OPERATIONS.md match the code they describe"

# ── C8a: both pasteable CI pipelines pin the wardyn checkout they EXECUTE ───
#
# F007 — both pasteable pipelines fetch cjohnstoniv/wardyn and then EXECUTE that
# checkout's scripts/ci-run.sh inside a job the same files tell you to seed with
# the consumer's ANTHROPIC_API_KEY. Unpinned, that is every push to Wardyn's
# default branch running shell in front of a stranger's secrets. The expected
# pin is DERIVED from the shipped version, so a release bump that forgets these
# two files fails here rather than shipping a pipeline pinned to last release.
GH_CI="${ROOT}/docs/ci/github-actions.yml"
AZ_CI="${ROOT}/docs/ci/azure-pipelines.yml"
shipped_ver="$(sed -n 's/.*Version = "\([^"]*\)".*/\1/p' "${ROOT}/internal/version/version.go" | head -1)"
[ -n "${shipped_ver}" ] || fail "could not read the shipped version out of internal/version/version.go — this guard would compare against nothing"
gh_ref="$(grep -oE '^[[:space:]]+ref:[[:space:]]*\S+' "${GH_CI}" | awk '{print $2}' | head -1 || true)"
[ -n "${gh_ref}" ] || fail "docs/ci/github-actions.yml's wardyn checkout has no \`ref:\` — it resolves to tip of the default branch, and the next step EXECUTES that checkout's scripts/ci-run.sh in a job holding the consumer's ANTHROPIC_API_KEY (F007)"
[ "${gh_ref}" = "v${shipped_ver}" ] \
  || fail "docs/ci/github-actions.yml pins the wardyn checkout at '${gh_ref}', but this tree ships v${shipped_ver} — bump it with the other version strings (RELEASING.md step 1b) so a pasted pipeline runs the release it documents (F007)"
az_branch="$(grep -oE 'git clone[^|]*--branch[[:space:]]+\S+' "${AZ_CI}" | awk '{for(i=1;i<=NF;i++) if ($i=="--branch") print $(i+1)}' | head -1 || true)"
[ -n "${az_branch}" ] || fail "docs/ci/azure-pipelines.yml clones cjohnstoniv/wardyn with no --branch — it clones the default branch, and the next step EXECUTES that clone's scripts/ci-run.sh in a job holding the consumer's secrets (F007)"
[ "${az_branch}" = "v${shipped_ver}" ] \
  || fail "docs/ci/azure-pipelines.yml pins the wardyn clone at '${az_branch}', but this tree ships v${shipped_ver} (F007)"
grep -q 'Pin the wardyn checkout' "${ROOT}/docs/CI.md" \
  || fail "docs/CI.md never explains why the wardyn checkout is pinned — the pin without the reason is the thing a consumer deletes as noise (F007)"
pass "C8a both CI examples pin the wardyn checkout they execute, at the shipped version"

# ── C8c: the migrator rationale names every ownership-requiring migration ───
#
# F034 — the enumeration justifying the one-way migrator/app-role split named
# 0053 (whose table the same upgrade CREATES two migrations earlier) and omitted
# 0052, 0058 and 0060. Derived: on the 0.6 -> 0.7 path, an ALTER TABLE is a
# hazard exactly when its table was created by a migration from an EARLIER
# release, and a CREATE OR REPLACE FUNCTION always is.
MIGDIR="${ROOT}/internal/db/migrations"
# Tables created at or before the last migration 0.6.x shipped (0049).
old_tables="$(for f in "${MIGDIR}"/00[0-4]*.sql; do
                [ -f "${f}" ] || continue
                grep -ioE 'CREATE TABLE (IF NOT EXISTS )?[a-z_]+' "${f}" || true
              done | awk '{print tolower($NF)}' | sort -u)"
[ -n "${old_tables}" ] || fail "no pre-0.7 CREATE TABLE found under ${MIGDIR#"${ROOT}/"} — this guard would check nothing (F034)"
ops_para="$(awk '/Which role becomes which is the whole procedure/{f=1} f{print} f&&/^Run this as the role you have today/{exit}' "${ROOT}/docs/OPERATIONS.md")"
[ -n "${ops_para}" ] || fail "docs/OPERATIONS.md no longer carries the migrator/app-role rationale — re-anchor this guard (F034)"
for f in "${MIGDIR}"/00[5-9]*.sql "${MIGDIR}"/0[1-9]*.sql; do
  [ -f "${f}" ] || continue
  num="$(basename "${f}" | cut -c1-4)"
  hazard=no
  while read -r tbl; do
    [ -n "${tbl}" ] || continue
    grep -qx "${tbl}" <<<"${old_tables}" && hazard=yes
  done <<< "$(grep -ioE '^[[:space:]]*ALTER TABLE [a-z_]+' "${f}" | awk '{print tolower($NF)}' | sort -u || true)"
  # A pg_temp.* helper lives only in the migrator's own session, so it never
  # replaces a function an earlier release created — no ownership needed.
  # Capture, then match (C8h's reason below): no `grep | grep -q` under pipefail.
  _fns="$(grep -i 'CREATE OR REPLACE FUNCTION' "${f}" || true)"
  [ -n "${_fns}" ] && grep -viq 'FUNCTION pg_temp\.' <<<"${_fns}" && hazard=yes
  [ "${hazard}" = yes ] || continue
  grep -qF "\`${num}\`" <<<"${ops_para}" \
    || fail "migration ${num} ALTERs a table an earlier release created (or replaces a function it created), so it needs the migrator to OWN that object — and docs/OPERATIONS.md's migrator/app-role rationale never names it. That enumeration is the whole justification for the one-way role split (F034)"
done
pass "C8c the migrator rationale names every ownership-requiring migration on the upgrade path"

# ── C8h: the split-role upgrade note grants every table this release creates ─
#
# R2-0008 / R2-0079: an app role that does not get new tables through ALTER
# DEFAULT PRIVILEGES needs each table a release's migrations create granted by
# hand, and the CHANGELOG's split-role bullets are that list. Twice it missed
# tables, and wardynd then failed at boot or on the first write. Derived: every
# table a migration numbered UNRELEASED_FROM or later creates is named in a
# "Split-role installs" bullet of a CHANGELOG section since the last FINAL
# release: [Unreleased] and every release candidate above that release's own
# section (or the file's end, once older sections move to docs/releases). An
# upgrade from the last final release runs every migration since, whichever
# release candidates came between, so one candidate's bullet never stands in for
# the others. UNRELEASED_FROM is the first migration that final release does not
# ship; move it only when a final release is cut (RELEASING.md, step 1), never at
# a release candidate.
UNRELEASED_FROM=0302 # v0.10.6, the last final release, ships migrations up to 0301
split_note="$(awk '
  /^## \[/ && !/^## \[Unreleased\]/ && !/-rc\.[0-9]+\]/ { exit }
  /^- Split-role installs/ { on = 1; print; next }
  on && (/^- / || /^#/ || /^$/) { on = 0 }
  on { print }
' "${ROOT}/CHANGELOG.md")"
[ -n "${split_note}" ] || fail "CHANGELOG.md carries no \"Split-role installs\" bullet — re-anchor this guard (C8h)"
newest="$(basename "$(ls "${MIGDIR}"/[0-9][0-9][0-9][0-9]_*.sql | tail -1)" | cut -c1-4)"
# Right after a release cut UNRELEASED_FROM is the next number and nothing is checked, which is correct; set any
# higher it skips migrations that exist (or will be taken by the next lane), so the check would prove nothing.
[ "$((10#${UNRELEASED_FROM}))" -le "$((10#${newest} + 1))" ] \
  || fail "UNRELEASED_FROM ${UNRELEASED_FROM} is above the next migration number $((10#${newest} + 1)) (newest is ${newest}): the split-role check reads no migration it should (C8h). Set it to the first migration after the last release"
# One integer anchor misses a forward-port into an older open band: release/0.10 keeps taking 03xx files after
# main's anchor has moved past them (#4531). For each open band that a release line owns and that ends below the
# anchor, a file of that band the line's newest final tag does not carry is read too. A checkout with no such tag
# says so and reads the anchor alone.
extra_files=" "
extra_n=0
band_rows="$(grep -v -e '^#' -e '^$' "${ROOT}/internal/db/migration_bands.tsv" || true)"
while IFS=$'\t' read -r b_first b_last b_open _b_branches _b_follows b_tags; do
  [ "${b_open}" = yes ] && [ "${b_tags}" != - ] || continue
  [ "$((10#${b_last}))" -lt "$((10#${UNRELEASED_FROM}))" ] || continue
  b_tag="$(git -C "${ROOT}" tag -l --sort=-v:refname "${b_tags}" 2>/dev/null | grep -v -e '-' | head -1 || true)"
  if [ -z "${b_tag}" ]; then
    echo "note: no final tag matches ${b_tags}, so band ${b_first}-${b_last} is read from the anchor alone (C8h)" >&2
    continue
  fi
  shipped="$(git -C "${ROOT}" ls-tree --name-only "${b_tag}" -- internal/db/migrations/ | xargs -n1 basename)"
  for f in "${MIGDIR}"/[0-9][0-9][0-9][0-9]_*.sql; do
    num="$(basename "${f}" | cut -c1-4)"
    [ "$((10#${num}))" -ge "$((10#${b_first}))" ] && [ "$((10#${num}))" -le "$((10#${b_last}))" ] || continue
    grep -qxF "$(basename "${f}")" <<<"${shipped}" && continue
    extra_files="${extra_files}${f} "
    extra_n=$((extra_n + 1))
  done
done <<<"${band_rows}"
checked=0
new_tables=""
for f in "${MIGDIR}"/[0-9][0-9][0-9][0-9]_*.sql; do
  num="$(basename "${f}" | cut -c1-4)"
  [ "$((10#${num}))" -ge "$((10#${UNRELEASED_FROM}))" ] || [[ "${extra_files}" == *" ${f} "* ]] || continue
  while read -r tbl; do
    [ -n "${tbl}" ] || continue
    checked=$((checked + 1))
    new_tables="${new_tables} ${tbl}"
    grep -qF "\`${tbl}\`" <<<"${split_note}" \
      || fail "migration ${num} creates table ${tbl}, and no CHANGELOG \"Split-role installs\" bullet since the last final release grants it: a split-role install that upgrades from that release by the notes cannot use the table (C8h). Name it in the bullet of the release that adds it"
  done <<< "$(grep -ioE 'CREATE TABLE (IF NOT EXISTS )?([%0-9$a-z_]+\.)?[a-z_]+' "${f}" | awk '{t = $NF; sub(/.*\./, "", t); print tolower(t)}' | sort -u || true)"
done
pass "C8h the split-role upgrade notes since the last final release grant all ${checked} tables created since migration ${UNRELEASED_FROM}, and by ${extra_n} later file(s) of older open bands"

# ── C8h (verbs): the note grants every VERB the code uses on a table it names ─
#
# FR-0158, the third miss of this class: the note named person_invitations (so
# the table-name check above passed) under SELECT, INSERT, UPDATE, while the
# SCIM purge DELETEs from it, and a split-role install that followed the note
# could never finish a leaver purge. Derived: for each table the note grants,
# the verbs it grants it (the "SELECT, ... on" group the name sits in) must
# cover every verb that non-test Go SQL uses on it. A verb is read off one SQL
# string literal: DELETE FROM t; UPDATE t SET; INSERT INTO t ... DO UPDATE; a
# FROM t with FOR [NO KEY] UPDATE. A statement assembled from several literals
# is judged per literal, so this is a floor, not a proof.
#
# The whole bullet is read, a sentence at a time: each "`VERBS` on `t`, ..." group
# grants the tables its own sentence names (the verbs reset at every sentence, so
# the prose after a grant never inherits it). Every table the note names (and
# every one a migration since UNRELEASED_FROM creates) must land in that map, else
# a rephrased note could shrink what this reads without any failure. SQL that runs on the MIGRATOR
# connection (migrator_sql: the app role never executes it) is not counted
# against the app role.
all_tables="$(cat "${MIGDIR}"/[0-9][0-9][0-9][0-9]_*.sql | grep -ioE 'CREATE TABLE (IF NOT EXISTS )?[a-z_]+' | awk '{print tolower($NF)}' | sort -u | tr '\n' ' ')"
migrator_sql="internal/db/deployment_version_record.go" # RecordDeploymentVersion (a file of its own), run by migrateRecordingVersion on the migrator DSN
verb_report="$(cd "${ROOT}" && printf '%s\n' "${split_note}" | tr '\n' ' ' | NEW_TABLES="${new_tables}" ALL_TABLES="${all_tables}" MIGRATOR_SQL="${migrator_sql}" perl -e '
  my $note = <STDIN>;
  my (%has, $verbs);
  for my $sentence (split /(?<=\.)\s+(?=[A-Z])/, $note) {
    $verbs = undef;
    while ($sentence =~ /`?(SELECT(?:,\s+[A-Z]+)*)`?\s+on\b|`([a-z][a-z_]*)`/g) {
      if (defined $1) { ($verbs = $1) =~ s/\s+/ /g; next }
      $has{$2} = $verbs if defined $verbs;
    }
  }
  my %made = map { $_ => 1 } split " ", $ENV{ALL_TABLES};
  my %named = map { $_ => 1 } ($note =~ /`([a-z][a-z_]*)`/g);
  for my $t (sort(keys %named), sort split " ", $ENV{NEW_TABLES}) {
    next unless $made{$t} || grep { $_ eq $t } split " ", $ENV{NEW_TABLES};
    print "$t is a table the note names, but no \"VERBS on\" group of its sentence grants it\n" unless exists $has{$t};
  }
  my %migrator = map { $_ => 1 } split " ", $ENV{MIGRATOR_SQL};
  my @files = grep { !/_test\.go$/ && !$migrator{$_} } split /\n/, `find internal cmd -name "*.go" -not -path "*/testdata/*"`;
  my %need;
  for my $f (@files) {
    open my $h, "<", $f or next; local $/; my $src = <$h>; close $h;
    while ($src =~ /`([^`]*)`|"((?:[^"\\\n]|\\.)*)"/g) {
      my $l = defined $1 ? $1 : $2;
      for my $t (keys %has) {
        $need{$t}{DELETE} ||= $f if $l =~ /\bDELETE\s+FROM\s+$t\b/i;
        $need{$t}{UPDATE} ||= $f if $l =~ /\bUPDATE\s+$t\s+SET\b/i
          || ($l =~ /\bINSERT\s+INTO\s+$t\b/i && $l =~ /\bDO\s+UPDATE\b/i)
          || ($l =~ /\bFROM\s+$t\b/i && $l =~ /\bFOR\s+(NO\s+KEY\s+)?UPDATE\b/i);
        $need{$t}{INSERT} ||= $f if $l =~ /\bINSERT\s+INTO\s+$t\b/i;
      }
    }
  }
  for my $t (sort keys %need) { for my $v (sort keys %{$need{$t}}) {
    print "$t needs $v ($need{$t}{$v}) but the note grants it only: $has{$t}\n" unless $has{$t} =~ /\b$v\b/;
  } }
')"
[ -z "${verb_report}" ] || {
  printf '%s\n' "${verb_report}" >&2
  fail "the newest CHANGELOG \"Split-role installs\" bullet grants a table fewer verbs than non-test SQL uses on it: a split-role install that follows the note fails at that statement (C8h verbs). Move the table to a group that carries the verb"
}
pass "C8h the split-role upgrade note grants every verb the code uses on the tables it names"

# The migrator unit is exempt from the check above as a whole file, so it may hold exactly
# the one statement the migrator connection runs and nothing else: an application-role
# statement added to it would never be counted. The detector is proven on a fixture first.
# Whitespace is collapsed first, so a statement written over several lines is still seen.
migrator_unit_dml() { tr -s '[:space:]' ' ' < "$1" | grep -ohiE 'INSERT[[:space:]]+INTO[[:space:]]+[a-z_]+|DELETE[[:space:]]+FROM[[:space:]]+[a-z_]+|UPDATE[[:space:]]+[a-z_]+[[:space:]]+SET' | sort -u | tr '\n' ' ' | sed 's/ $//'; }
printf 'INSERT INTO deployment_versions (a) VALUES (1)\nUPDATE sessions SET x = 1\n' > "${WORK}/migrator-unit-fixture.go"
[ "$(migrator_unit_dml "${WORK}/migrator-unit-fixture.go")" != "INSERT INTO deployment_versions" ] \
  || fail "the migrator-unit detector missed an added application-role statement (C8h)"
printf 'INSERT INTO deployment_versions (a) VALUES (1)\nq := `\n  DELETE\n  FROM leases`\n' > "${WORK}/migrator-unit-fixture-multiline.go"
[ "$(migrator_unit_dml "${WORK}/migrator-unit-fixture-multiline.go")" != "INSERT INTO deployment_versions" ] \
  || fail "the migrator-unit detector missed a statement written over several lines (C8h)"
[ "$(migrator_unit_dml "${ROOT}/${migrator_sql}")" = "INSERT INTO deployment_versions" ] \
  || fail "${migrator_sql} is exempt from the application-role verb check and may hold only the RecordDeploymentVersion statement; it holds: $(migrator_unit_dml "${ROOT}/${migrator_sql}" | tr '\n' ';') (C8h)"
pass "C8h the migrator-unit exemption covers only the RecordDeploymentVersion statement"

# ── C9: every "helm install wardyn" recipe carries its render-time refusals ─
#
# X1a-F1 / X1c-F1 (v0.7.4) — three front-door "helm install wardyn" recipes
# rendered non-zero: values.yaml ships a non-empty postgres.dsn.secretRef.name
# default, so templates/secret.yaml `fail`s any install that doesn't wire an
# age identity; a k8s.enabled=true install with no runs-namespace choice
# `fail`s at templates/rbac.yaml; and a k8s.enabled=true install with no
# k8s.proxyImage `fail`s at templates/deployment.yaml. (The CC2/CC3 pin
# refusal, B12b-F7, retired in 0.7.8 when the policy floor moved to CC1.)
# Nothing caught any of this, because a fenced shell recipe is prose
# to every other guard here. Extracts every fenced ```sh/```bash block across
# the front-door docs that pastes a `helm install`/`helm upgrade --install
# wardyn` command and checks it against the render-time refusals.
# Ceiling: text-only (does not actually `helm template` the block) — an
# elided `...` placeholder snippet is excluded, not validated.
helm_recipe_docs="README.md docs/VERIFY.md .claude/skills/wardyn-k8s-setup/SKILL.md deploy/helm/wardyn/README.md"
n_blocks=0
for relpath in ${helm_recipe_docs}; do
  doc="${ROOT}/${relpath}"
  [ -f "${doc}" ] || fail "${relpath} moved — this guard would check nothing (C9)"
  rm -f "${WORK}"/c9-block-*
  awk -v out="${WORK}/c9-block-" '
    /^[[:space:]]*```/ {
      if (fenced) { fenced = 0; print block > (out n); close(out n); n++; block = "" }
      else { fenced = 1; block = "" }
      next
    }
    fenced { block = block $0 "\n" }
  ' "${doc}"
  for b in "${WORK}"/c9-block-*; do
    [ -f "${b}" ] || continue
    grep -qE 'helm (install|upgrade --install) wardyn([[:space:]]|$)' "${b}" || continue
    grep -qF '...' "${b}" && continue   # elided partial snippet, not a pasteable recipe
    n_blocks=$((n_blocks + 1))
    grep -qE 'secrets\.(ageKeyFromSecret|allowEphemeralAgeKey)|postgres\.dsn\.secretRef\.name=""' "${b}" \
      || fail "${relpath} has a fenced 'helm install wardyn' block with no age-key source (secrets.ageKeyFromSecret / secrets.allowEphemeralAgeKey / an explicit postgres.dsn.secretRef.name=\"\") — postgres.dsn.secretRef.name defaults non-empty (values.yaml), so this render fails closed at templates/secret.yaml (C9): $(head -1 "${b}")"
    if grep -qE 'k8s\.enabled=true' "${b}"; then
      grep -qE 'k8s\.(runsNamespace|allowRunsInReleaseNamespace)' "${b}" \
        || fail "${relpath} has a fenced k8s.enabled=true 'helm install wardyn' block with no runs-namespace choice (k8s.runsNamespace or k8s.allowRunsInReleaseNamespace) — templates/rbac.yaml fails this render (C9): $(head -1 "${b}")"
      grep -qE 'k8s\.proxyImage' "${b}" \
        || fail "${relpath} has a fenced k8s.enabled=true 'helm install wardyn' block with no k8s.proxyImage — templates/deployment.yaml refuses to render k8s.enabled without one (C9): $(head -1 "${b}")"
    fi
  done
done
rm -f "${WORK}"/c9-block-*
[ "${n_blocks}" -ge 3 ] || fail "found only ${n_blocks} fenced 'helm install wardyn' blocks across the front-door docs — this guard would check nothing (C9)"
pass "C9 every fenced 'helm install wardyn' block carries an age-key source and, with k8s.enabled=true, a runs-namespace choice and a k8s.proxyImage"

# ── R-02: both charts' runs Roles grant every list and watch the k8s driver issues ───
#
# R-02 (v0.7.4) — the chart's Role and the substrate's API calls drifted apart
# silently: the orphan sweep started LISTING Secrets and NetworkPolicies while
# rbac.yaml still granted neither and its own comment block said "NO get/list".
# Nothing caught it, because every k8s test runs against client-go's fake
# clientset, which enforces no RBAC at all. This reads the verbs the substrate
# actually issues out of the code and requires the rendered rule to carry them.
#
# Scope: the `list` and `watch` verbs on both charts' runs-namespace Roles (the
# server's k8s-runner Role, runnerd's -runs Role), keyed on the API group and
# RESOURCE each `.List(` or `.Watch(` call is made on, plus R-02b's subresource
# rows. One negative: no rule whose resources name secrets or * may grant get,
# list, watch or *. Deliberately not a full verb audit.
# Ceilings: the extractor requires the accessor and the call on the SAME line, so
# a call split across lines is invisible to it. Rules are read from the
# templates in one shape only (apiGroups first; one-line flow lists of
# double-quoted items); any other shape fails the guard rather than being
# skipped.
k8s_src="${ROOT}/internal/runner/k8s"
# Both charts' runs-namespace Roles: the server's k8s-runner Role and runnerd's <name>-runs Role, which
# scripts/test-helm-runnerd.sh holds to the server's rule for rule (plus pods: patch).
rbacs="${ROOT}/deploy/helm/wardyn/templates/rbac.yaml ${ROOT}/deploy/helm/wardyn-runnerd/templates/rbac.yaml"
[ -d "${k8s_src}" ] || fail "internal/runner/k8s moved — this guard would check nothing (R-02)"
for f in ${rbacs}; do
  [ -f "${f}" ] || fail "${f#"${ROOT}/"} moved — this guard would check nothing (R-02)"
done
# Map a client-go typed accessor to the RBAC API group and resource it needs a verb on.
# Non-test sources only: a _test.go file lists PVCs through the FAKE clientset
# to assert the driver never created one, which is a test's own bookkeeping and
# not a verb wardynd ever issues (and granting pvc:list would be wrong).
k8s_files="$(find "${k8s_src}" -maxdepth 1 -name '*.go' ! -name '*_test.go' | sort)"
[ -n "${k8s_files}" ] || fail "no non-test .go files under internal/runner/k8s — this guard would check nothing (R-02)"
# Namespaced accessors only (they take the namespace): a cluster-scoped list such as Nodes() is
# the ClusterRole's to grant, never this Role's. Each output line is "<API group> <Kind>", the core
# group spelled "core".
for pair in list:List watch:Watch; do
  verb="${pair%%:*}" call="${pair#*:}"
  # shellcheck disable=SC2086
  grep -hoE "(CoreV1|NetworkingV1|RbacV1)\(\)\.[A-Za-z]+\([^)]+\)\.${call}\(" ${k8s_files} \
    | sed -E 's/^(CoreV1|NetworkingV1|RbacV1)\(\)\.([A-Za-z]+)\(.*/\1 \2/; s/^CoreV1 /core /; s/^NetworkingV1 /networking.k8s.io /; s/^RbacV1 /rbac.authorization.k8s.io /' \
    | sort -u > "${WORK}/k8s-${verb}-kinds"
  [ -s "${WORK}/k8s-${verb}-kinds" ] || fail "no .${call}( call found in internal/runner/k8s — this guard would check nothing (R-02)"
done
# A chart's runs-namespace Role blocks only: kind: Role named *-k8s-runner (server) or *-runs (runnerd).
# Never the ClusterRole, runnerd's own-namespace Role (secrets get, by design), its workloads Role or
# the server's ground-truth sensor Role (patch on one named Secret).
runs_role() {
  awk 'function flush() { if (role && runs) printf "%s", buf; buf = ""; role = 0; runs = 0 }
       /^---/ { flush(); next }
       { buf = buf $0 "\n" }
       /^kind: Role$/ { role = 1 }
       /^  name: .*-(k8s-runner|runs)$/ { runs = 1 }
       END { flush() }' "$1"
}
# One line per rule of a runs Role: its field lines joined, comment and template lines dropped, so each
# check reads one whole rule whatever its field order (resourceNames before verbs, apiGroups not first).
rules() {
  awk '/^[[:space:]]*#/ { next }
       /^  - [A-Za-z]+:/ { if (r != "") print r; r = $0; next }
       r != "" && /^    [A-Za-z]+:/ { r = r " " $0 }
       END { if (r != "") print r }' "$1"
}

# R-02b (#1426) — the same drift on subresources, which no `.List(` ever names:
# dropping `pods/log get`, `pods/ephemeralcontainers update` or `pods/exec` from
# the Role leaves every fake-clientset test green and 403s on a real cluster.
# One row per call site: "<code pattern>@<resource>@<verbs the Role must carry>".
# The exec row is the executor constructors, not a clientset accessor: the
# websocket leg issues a GET (verb "get") and the SPDY leg a POST ("create").
# Comment lines are skipped so a doc mention never satisfies a row.
# shellcheck disable=SC2016
sub_rows='\.GetLogs\(@pods/log@get
\.UpdateEphemeralContainers\(@pods/ephemeralcontainers@update
remotecommand\.New(SPDY|WebSocket)Executor\(@pods/exec@get create'
for f in ${rbacs}; do
  rel="${f#"${ROOT}/"}"
  runs_role "${f}" > "${WORK}/rbac-role"
  [ -s "${WORK}/rbac-role" ] || fail "${rel} no longer contains its runs-namespace Role — this guard would check nothing (R-02)"
  # Flow-style lists only: a block-style list would hide its items from every check below.
  if grep -qE '^ +(apiGroups|resources|resourceNames|verbs):[[:space:]]*$' "${WORK}/rbac-role"; then
    fail "${rel}'s runs Role writes a rule field as a block-style list — R-02 reads flow-style [...] lists only (R-02)"
  fi
  # One shape only, so no rule can hide from the checks below: after `rules:`, every line is a comment, a
  # one-line template directive, or one field written as a one-line flow list of double-quoted items.
  _odd="$(awk '/^rules:$/ { r = 1; next } r' "${WORK}/rbac-role" \
    | grep -vE '^[[:space:]]*#|^\{\{-? ?(if|else|end|with|range)[^}]*\}\}$' \
    | sed -E 's/\{\{-? ?(if|else|end)( [^}]*)?\}\}//g; /^    resourceNames: /s/\{\{[^}]*\}\}//g' \
    | grep -vE '^(  - apiGroups|    (resources|resourceNames|verbs)): \[("[^"]*"|, )*\]$' || true)"
  [ -z "${_odd}" ] || fail "${rel}'s runs Role has a rule line outside the one shape R-02 reads (apiGroups first; one-line flow lists of double-quoted items): ${_odd} (R-02)"
  rules "${WORK}/rbac-role" > "${WORK}/rbac-rules"
  # CAPTURE, THEN MATCH — never `grep | grep -q` under `pipefail`: `grep -q`
  # exits on its first match while the upstream grep is still writing, the
  # upstream takes SIGPIPE, and pipefail reports the pipeline failed even
  # when the match was found.
  for verb in list watch; do
    while read -r grp kind; do
      [ -n "${kind}" ] || continue
      if [ "${grp}" = core ]; then grp=""; fi
      # Pods -> pods, Secrets -> secrets, NetworkPolicies -> networkpolicies.
      res="$(printf '%s' "${kind}" | tr 'A-Z' 'a-z')"
      _verbs="$(grep -F "apiGroups: [\"${grp}\"]" "${WORK}/rbac-rules" | grep -F "resources: [\"${res}\"]" | grep -oE 'verbs: \[[^]]*\]' || true)"
      grep -q "\"${verb}\"" <<<"${_verbs}" \
        || fail "internal/runner/k8s issues ${verb} on ${kind} but ${rel}'s runs Role grants no \"${verb}\" verb on \"${res}\" in API group \"${grp}\" — on a real cluster that call 403s (every k8s test uses a fake clientset, which enforces no RBAC) (R-02)"
    done < "${WORK}/k8s-${verb}-kinds"
  done
  # No Secret read verb, in any configuration: get, list or watch on secrets reads every Secret in the
  # runs namespace in plaintext, the control plane's own included when runs share its namespace. Every
  # rule whose resources name secrets or * counts, in any API group; apiGroups first, the other fields in any order.
  _sec="$(grep -E 'resources: \[[^]]*"(secrets|\*)"' "${WORK}/rbac-rules" || true)"
  [ -n "${_sec}" ] || fail "${rel}'s runs Role has no secrets rule — this guard would check nothing (R-02)"
  _sec_verbs="$(grep -oE 'verbs: \[[^]]*\]' <<<"${_sec}" || true)"
  if grep -qE '"(get|list|watch|\*)"' <<<"${_sec_verbs}"; then
    fail "${rel}'s runs Role grants a read verb on secrets — the k8s driver never reads a Secret body and the Role must not allow it (R-02)"
  fi
  while IFS='@' read -r pat res verbs; do
    # shellcheck disable=SC2086
    _calls="$(grep -hE "${pat}" ${k8s_files} | grep -vE '^[[:space:]]*//' || true)"
    [ -n "${_calls}" ] || fail "no call matching '${pat}' in internal/runner/k8s — this guard would check nothing (R-02b)"
    _verbs="$(grep -F 'apiGroups: [""]' "${WORK}/rbac-rules" | grep -F "resources: [\"${res}\"]" | grep -oE 'verbs: \[[^]]*\]' || true)"
    for verb in ${verbs}; do
      grep -q "\"${verb}\"" <<<"${_verbs}" \
        || fail "internal/runner/k8s issues a call matching '${pat}' but ${rel}'s runs Role grants no \"${verb}\" verb on \"${res}\" — on a real cluster that call 403s (every k8s test uses a fake clientset, which enforces no RBAC) (R-02b)"
    done
  done <<<"${sub_rows}"
done
pass "R-02 both charts' runs Roles grant every list and watch internal/runner/k8s issues, and no Secret read verb"
pass "R-02b every subresource call internal/runner/k8s makes has its verbs on both charts' runs Roles"

# R-02c: the per-run Service grants. runAddressAccess is the one list of what the driver's Service and EndpointSlice
# calls need (its unit test holds every recorded call to it); the server chart's runs Role must grant exactly it, and
# runnerd's, whose runner mode makes no Service and whose chart renders no admission policy to bound one, neither.
addr_go="${k8s_src}/agentsandbox_keep.go"
awk '/^var runAddressAccess = /{on=1; next} on && /^}/{exit} on' "${addr_go}" > "${WORK}/addr-access"
[ -s "${WORK}/addr-access" ] || fail "runAddressAccess moved out of internal/runner/k8s/agentsandbox_keep.go — this guard would check nothing (R-02c)"
runs_role "${ROOT}/deploy/helm/wardyn/templates/rbac.yaml" > "${WORK}/rbac-role-server"
for res in services endpointslices; do
  want="$(grep -oE "Resource: \"${res}\", Verb: \"[a-z]+\"" "${WORK}/addr-access" | sed -E 's/.*Verb: "([a-z]+)"/"\1"/' | paste -sd, - | sed 's/,/, /g')"
  [ -n "${want}" ] || fail "runAddressAccess names no ${res} verb — this guard would check nothing (R-02c)"
  [ "$(grep -c "resources: \[\"${res}\"\]" "${WORK}/rbac-role-server")" = 1 ] \
    || fail "deploy/helm/wardyn/templates/rbac.yaml's runs Role does not have exactly one ${res} rule (R-02c)"
  got="$(grep -A1 "resources: \[\"${res}\"\]" "${WORK}/rbac-role-server" | sed -nE 's/^ *verbs: \[(.*)\]$/\1/p')"
  [ "${got}" = "${want}" ] \
    || fail "deploy/helm/wardyn/templates/rbac.yaml's runs Role grants [${got}] on ${res}, but runAddressAccess lists [${want}] — the Role must grant exactly what the driver's per-run Service calls use (R-02c)"
done
grep -B1 'resources: \["endpointslices"\]' "${WORK}/rbac-role-server" | grep 'apiGroups: \["discovery.k8s.io"\]' >/dev/null \
  || fail "deploy/helm/wardyn/templates/rbac.yaml's endpointslices rule is not in apiGroups [\"discovery.k8s.io\"] (R-02c)"
# Read as sets: a rule naming services, endpointslices, endpoints or a wildcard among other resources, or a rule in a
# wildcard API group, would grant more than the two exact rules above.
[ "$(grep -cE 'resources: \[[^]]*"(services|endpointslices|endpoints|\*)"' "${WORK}/rbac-role-server")" = 2 ] \
  || fail "deploy/helm/wardyn/templates/rbac.yaml's runs Role names services, endpointslices, endpoints or a wildcard resource in a rule other than its two per-run Service rules (R-02c)"
if grep -qE 'apiGroups: \[[^]]*"\*"' "${WORK}/rbac-role-server"; then
  fail "deploy/helm/wardyn/templates/rbac.yaml's runs Role has a rule in a wildcard API group (R-02c)"
fi
runs_role "${ROOT}/deploy/helm/wardyn-runnerd/templates/rbac.yaml" > "${WORK}/rbac-role-runnerd"
if grep -qE 'resources: \[[^]]*"(services|endpointslices|endpoints|\*)"' "${WORK}/rbac-role-runnerd"; then
  fail "deploy/helm/wardyn-runnerd/templates/rbac.yaml's runs Role grants services or endpointslices — runner mode makes no per-run Service and must not hold them (R-02c)"
fi
pass "R-02c the server chart's runs Role grants exactly runAddressAccess on services and endpointslices; runnerd's grants neither"

echo "test-claims-match-code: self-test PASS"
