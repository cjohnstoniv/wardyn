#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# Generate (or verify) THIRD-PARTY-NOTICES.md and licenses/texts/.
#
# WHY THIS IS CHECKED IN. MIT, BSD, ISC and OFL-1.1 all require their copyright and
# permission notice to accompany the distribution. Wardyn distributes statically
# linked Go binaries and container images; those are copies. Telling a recipient to
# run `go-licenses report ./...` themselves moves our obligation onto them, which is
# not compliance. The generated files ship with the artifact.
#
# SCOPE IS ./cmd/..., NOT ./... — a notice describes what is DISTRIBUTED, not what
# the test suite imports. The merge gate (`make licenses`) is the one that runs over
# everything.
#
# DETERMINISM. Output must be byte-identical between a laptop and CI or the drift
# gate is useless: LC_ALL=C sort everywhere, no timestamps, no hostnames, and never
# emit pnpm's `paths[]` (they are absolute — /home/<you>/... locally, /home/runner/...
# in CI).
#
# PACKAGES THAT PUBLISH NO LICENCE FILE. A runtime UI dependency can declare a licence
# in package.json yet ship no LICENCE file in its npm tarball. Harvesting text from the
# installed tree alone would silently emit nothing for it. Such a package is listed
# explicitly with its declared licence and copyright holder, and the canonical text
# for that licence id is included once under licenses/texts/common/. Silence is not
# an option here; an empty section is. (An empty author or homepage is NOT that case:
# the records are read with a non-whitespace separator so those fields keep their
# place — scripts/ui-licenses-tsv.sh, #2465.)
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C

GO_LICENSES_VERSION="$(grep -oP '^GO_LICENSES_VERSION\s*\?=\s*\K\S+' Makefile)"
NOTICES=THIRD-PARTY-NOTICES.md
TEXTS=licenses/texts
mode="${1:---check}"

tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT

# go-licenses reports a licence URL it could not discover (a vanity host such as gopkg.in unreachable) as
# `Unknown` and says so on stderr. That is the network, not a changed dependency: for such a row, and only
# then, keep the committed URL. The licence is never taken from the committed row, so a licence change
# still shows as drift. Args: $1 committed notices, $2 go-licenses stderr; stdin and stdout are go.csv.
notices_keep_url() {
  awk -F, -v OFS=, -v committed="$1" -v errf="$2" '
    BEGIN {
      pfx = "Error discovering license URL: getting file URL in library "
      # Go'"'"'s pseudo-version forms: vX.0.0-T-H, vX.Y.Z-pre.0.T-H and vX.Y.Z-0.T-H (T 14 digits, H a 12-hex commit).
      pseudo = "^v[0-9]+[.](0[.]0-|[0-9]+[.][0-9]+-([^+]*[.])?0[.])"
      for (i = 0; i < 14; i++) pseudo = pseudo "[0-9]"
      pseudo = pseudo "-"; for (i = 0; i < 12; i++) pseudo = pseudo "[0-9a-f]"
      pseudo = pseudo "$"
      while ((getline line < errf) > 0) if (index(line, pfx)) errs[++ne] = line
      while ((getline line < committed) > 0) {
        n = split(line, f, "|")
        if (n < 4) continue
        m = f[2]; u = f[4]
        gsub(/^ *`|` *$/, "", m); gsub(/^ +| +$/, "", u)
        if (m != "" && u != "" && u != "Unknown" && !(m in url)) url[m] = u
      }
    }
    $2 == "Unknown" && ($1 in url) {
      for (i = 1; i <= ne; i++) if (index(errs[i], pfx $1 ":")) {
        # Keep the URL only for the version that failed: a bumped module must still show as drift.
        v = ""
        if (match(errs[i], /ModuleInfo\(ctx, "[^"]*", "[^"]*"\)/)) { split(substr(errs[i], RSTART, RLENGTH), q, "\""); v = q[4] }
        # A pseudo-version appears in a URL only as its commit, so it is kept only for a URL of the form
        # https://github.com/<owner>/<repo>/blob/<that commit>/...; any other version must appear as itself.
        if (v ~ pseudo) {
          nu = split(url[$1], up, "/")
          if (nu < 8 || up[1] != "https:" || up[2] != "" || up[3] != "github.com" || up[6] != "blob" || up[7] != substr(v, length(v) - 11)) continue
        } else if (v == "" || !index(url[$1], "/" v "/")) continue
        print "WARNING: notices: could not check the licence URL of " $1 " (go-licenses could not reach it); keeping the committed URL." > "/dev/stderr"
        $2 = url[$1]
        break
      }
    }
    { print }
  '
}

# ── Go: the production build is -tags docker,k8s ─────────────────────────────
go_licenses() {
  GOFLAGS=-tags=docker,k8s go run "github.com/google/go-licenses@${GO_LICENSES_VERSION}" "$@" 2>> "$tmp/go-licenses.err"
}
# A tool failure is not drift: under `set -e` it would end the script before the
# drift block prints go-licenses.err, leaving only make's "Error 1" (#3246).
if ! { go_licenses report ./cmd/... > "$tmp/go.csv" &&
       go_licenses save ./cmd/... --save_path="$tmp/gotexts" --force >/dev/null; }; then
  echo "ERROR: go-licenses failed, so the notices were not checked (this is the tool failing, not drift). Its stderr:"
  head -n 100 "$tmp/go-licenses.err"
  exit 1
fi

# The macOS VM helper builds only for darwin/arm64 with cgo, so the pass above never sees its modules
# (Code-Hex/vz). A second pass reports it under that target, from a go-licenses binary built for this
# machine: `go run` would build the tool for darwin too. A module both passes list is kept once.
darwin_pass() {
  local bin="$tmp/bin/go-licenses"
  GOBIN="$tmp/bin" go install "github.com/google/go-licenses@${GO_LICENSES_VERSION}" 2>> "$tmp/go-licenses.err" || return 1
  GOOS=darwin GOARCH=arm64 CGO_ENABLED=1 GOFLAGS=-tags=docker,k8s "$bin" report ./cmd/wardyn-macvm 2>> "$tmp/go-licenses.err" > "$tmp/go-darwin.csv" || return 1
  GOOS=darwin GOARCH=arm64 CGO_ENABLED=1 GOFLAGS=-tags=docker,k8s "$bin" save ./cmd/wardyn-macvm --save_path="$tmp/gotexts-darwin" --force >/dev/null 2>> "$tmp/go-licenses.err" || return 1
}
if ! darwin_pass; then
  echo "ERROR: go-licenses failed for the darwin/arm64 pass, so the notices were not checked (this is the tool failing, not drift). Its stderr:"
  head -n 100 "$tmp/go-licenses.err"
  exit 1
fi
[ -s "$tmp/go-darwin.csv" ] || { echo "ERROR: the darwin pass listed no modules. Failing closed."; exit 1; }
# Keep only what the first pass lacks, matched by licence URL: the darwin pass reports a package where the
# first reports its module (golang.org/x/sys/unix for golang.org/x/sys).
# Two `Unknown` URLs must not merge two modules, so an `Unknown` is keyed by its module.
awk -F, 'NR==FNR { seen[$2 == "Unknown" ? $1 : $2] = 1; next } !seen[$2 == "Unknown" ? $1 : $2]' "$tmp/go.csv" "$tmp/go-darwin.csv" > "$tmp/go-darwin-new.csv"
while IFS=, read -r mod _; do
  mkdir -p "$tmp/gotexts/$(dirname "$mod")"
  cp -r "$tmp/gotexts-darwin/$mod" "$tmp/gotexts/$(dirname "$mod")/"
done < "$tmp/go-darwin-new.csv"
cat "$tmp/go-darwin-new.csv" >> "$tmp/go.csv"
# A vanity host's fetchMeta failing is the network, not a changed dependency (#3246 is the sibling for a tool failure).
if [ "$mode" = "--check" ]; then
  git show :"$NOTICES" > "$tmp/committed.md"
  notices_keep_url "$tmp/committed.md" "$tmp/go-licenses.err" < "$tmp/go.csv" > "$tmp/go.kept.csv"
  mv "$tmp/go.kept.csv" "$tmp/go.csv"
fi

# ── UI: prod dependencies only ───────────────────────────────────────────────
(cd ui && pnpm licenses list --prod --json) > "$tmp/ui.json"
n_ui=$(jq '[.[][]] | length' "$tmp/ui.json")
[ "$n_ui" -ge 1 ] || { echo "ERROR: examined 0 production UI packages — is ui/node_modules installed? Failing closed."; exit 1; }

rm -rf "$tmp/out"; mkdir -p "$tmp/out/go" "$tmp/out/npm" "$tmp/out/common"
# In-tree components that ship a third-party licence text of their own (listed in the index below).
mkdir -p "$tmp/out/in-tree/gitleaks"
cp internal/contentscan/gitleaks/LICENSE "$tmp/out/in-tree/gitleaks/LICENSE"
cp -r "$tmp/gotexts/." "$tmp/out/go/" 2>/dev/null || true
# go-licenses save nests under the module path; drop our own module.
rm -rf "$tmp/out/go/github.com/cjohnstoniv/wardyn"

# npm texts, plus the roster of packages that ship none
: > "$tmp/ui-missing.tsv"
scripts/ui-licenses-tsv.sh < "$tmp/ui.json" > "$tmp/ui.tsv"
while IFS=$'\x1f' read -r name vers lic author home path; do
  src=""
  if [ -n "$path" ]; then
    src=$(ls "$path"/LICENSE* "$path"/LICENCE* "$path"/license* 2>/dev/null | head -1 || true)
  fi
  if [ -n "$src" ]; then
    mkdir -p "$tmp/out/npm/$name"; cp "$src" "$tmp/out/npm/$name/LICENSE"
  else
    printf '%s\x1f%s\x1f%s\x1f%s\n' "$name" "$vers" "$lic" "${author:-$home}" >> "$tmp/ui-missing.tsv"
  fi
done < "$tmp/ui.tsv"

# Components a UI package bundles inside itself carry their own licence text too. The TSV's tabs become
# \x1f before the read, as for ui.tsv above: a tab IFS would merge an empty field into the next.
# A "<file>:<from>-<to>" path is a notice in a source file's header, shipped as <component>-NOTICE, and a
# "repo:<path>" one a notice the package does not carry, checked in at <path>; a "-" path ships nothing here,
# the licence's canonical text below covers it.
while IFS=$'\x1f' read -r pkg path comp _ _; do
  case "$pkg" in ''|'#'*) continue ;; esac
  [ "$path" = - ] && continue
  src="ui/node_modules/$pkg/${path%:*}"
  case "$path" in repo:*) src=${path#repo:} ;; esac
  [ -f "$src" ] || { echo "ERROR: $comp (bundled in $pkg): licence text $src is missing. Failing closed."; exit 1; }
  mkdir -p "$tmp/out/npm/$pkg"
  case "$path" in
    repo:*) cp "$src" "$tmp/out/npm/$pkg/$comp-NOTICE" ;;
    *:*-*) lines=${path##*:}; sed -n "${lines%-*},${lines#*-}p" "$src" > "$tmp/out/npm/$pkg/$comp-NOTICE" ;;
    *) cp "$src" "$tmp/out/npm/$pkg/$comp-LICENSE" ;;
  esac
done < <(tr '\t' '\037' < licenses/bundled-in-ui-packages.tsv)

# Canonical text for every licence id in use, so a package with no own text is
# still fully covered. Sourced from licenses/canonical/ (checked in, offline).
while IFS= read -r id; do
  [ -f "licenses/canonical/$id.txt" ] && cp "licenses/canonical/$id.txt" "$tmp/out/common/$id.txt"
done < <( { cut -d, -f3 "$tmp/go.csv"; jq -r '.[][] | .license // empty' "$tmp/ui.json"
            grep -vE '^[[:space:]]*(#|$)' licenses/bundled-in-ui-packages.tsv | cut -f5 | sed -E 's/ (AND|OR) /,/g'; } \
          | tr ',' '\n' | sed -E 's/^[[:space:]]+|[[:space:]]+$//g' | grep -v '^$' | sort -u )

# ── the index ────────────────────────────────────────────────────────────────
{
  echo "# Third-party notices"
  echo
  echo "Wardyn is Apache-2.0. This file lists the third-party components distributed"
  echo "with it and the licences they are distributed under. Verbatim licence texts are"
  echo "in \`licenses/texts/\` (\`licenses/\` under \`/usr/share/doc/wardyn/\` in the images and \`/usr/local/wardyn/share/doc/\` in the macOS runner package). Regenerate with \`make notices ARGS=fix\`; CI fails on drift."
  echo
  echo "The licence cell is go-licenses' single-id classification of each module's LICENSE file; where a module is distributed under more than one licence, licenses/texts/ carries the authoritative verbatim text."
  echo
  echo "## Go modules (compiled into the shipped binaries)"
  echo
  echo "Scope: reachable from \`./cmd/...\` under the production build tags \`docker,k8s\`, and from \`./cmd/wardyn-macvm\` built for darwin/arm64 with cgo (the macOS VM helper)."
  echo
  echo "| module | licence | source |"
  echo "|---|---|---|"
  sort -t, -k1,1 "$tmp/go.csv" | while IFS=, read -r mod url lic; do
    [ "$mod" = "github.com/cjohnstoniv/wardyn" ] && continue
    printf '| `%s` | %s | %s |\n' "$mod" "$lic" "$url"
  done
  echo
  echo "## UI packages (bundled into the console shipped inside wardynd)"
  echo
  echo "| package | version | licence |"
  echo "|---|---|---|"
  while IFS=$'\x1f' read -r name vers lic _ _ _; do
    printf '| `%s` | %s | %s |\n' "$name" "$vers" "$lic"
  done < "$tmp/ui.tsv"
  echo
  echo "## Fonts"
  echo
  echo "The console bundles the Inter and JetBrains Mono typefaces (\`@fontsource/inter\`,"
  echo "\`@fontsource/jetbrains-mono\`), both under the SIL Open Font License 1.1. The"
  echo "terminal uses the full JetBrains Mono build from the \`jetbrains-mono\` package (the"
  echo "font is OFL-1.1; the npm package that carries it declares MIT for its own packaging). The OFL"
  echo "text is in \`licenses/texts/common/OFL-1.1.txt\` and ships alongside the fonts in"
  echo "the built console. Reserved Font Names must not be reused by derived works."
  echo
  echo "## UI packages that publish no licence file"
  echo
  echo "These declare a licence in \`package.json\` but ship no licence file in their npm"
  echo "tarball. The declared licence and copyright holder are recorded here, and the"
  echo "canonical text for that licence is in \`licenses/texts/common/\`."
  echo
  if [ -s "$tmp/ui-missing.tsv" ]; then
    echo "| package | version | declared licence | copyright holder |"
    echo "|---|---|---|---|"
    sort "$tmp/ui-missing.tsv" | while IFS=$'\x1f' read -r n v l a; do
      printf '| `%s` | %s | %s | %s |\n' "$n" "$v" "$l" "$a"
    done
  else
    echo "None."
  fi
  echo
  echo "## Components bundled inside UI packages"
  echo
  echo "Third-party code a UI package ships inside its own tarball. Its licence text is in"
  echo "\`licenses/texts/npm/<package>/<component>-LICENSE\`, or its notice in \`<component>-NOTICE\` there; where the"
  echo "package ships no text for it, the canonical text is in \`licenses/texts/common/\` (list: \`licenses/bundled-in-ui-packages.tsv\`)."
  echo
  echo "| package | component | version | licence |"
  echo "|---|---|---|---|"
  grep -vE '^[[:space:]]*(#|$)' licenses/bundled-in-ui-packages.tsv | tr '\t' '\037' | while IFS=$'\x1f' read -r pkg _ comp vers lic; do
    printf '| `%s` | %s | %s | %s |\n' "$pkg" "$comp" "$vers" "$lic"
  done
  echo
  echo "## In-tree components derived from third-party projects"
  echo
  echo "Not dependencies — third-party source adapted into this repository, and therefore"
  echo "carrying that upstream project's notice-retention obligation into every build."
  echo
  echo "| path | upstream | licence |"
  echo "|---|---|---|"
  echo "| \`ui/src/app/components/ui/\` | shadcn/ui — https://ui.shadcn.com | MIT, Copyright (c) 2023 shadcn |"
  echo "| \`ui/e2e/demo/assets/player/\` | asciinema-player 3.16.0 | Apache-2.0; it bundles MIT code from Solid Primitives and solid-transition-group, with their texts in \`LICENSE-bundled\` beside it |"
  echo "| \`internal/contentscan/gitleaks/\` | gitleaks v8.30.1 rule data (\`config/gitleaks.toml\`, unmodified) — https://github.com/gitleaks/gitleaks | MIT, Copyright (c) 2019 Zachary Rice; text in \`licenses/texts/in-tree/gitleaks/LICENSE\` |"
  echo
  echo "## Components invoked as separate processes, not linked"
  echo
  echo "The agent container images apt-install \`asciinema\` (GPL-3.0), which \`wardyn-rec\`"
  echo "executes as a subprocess and never links. Publishing those images nonetheless"
  echo "conveys that binary; see \`deploy/images/THIRD-PARTY-GPL.md\` for the corresponding"
  echo "source offer covering it and every other GPL/LGPL package in the base images."
  echo
  echo "The reference Linux VM guest image (\`deploy/images/vm-linux\`, not published) copies Tetragon v1.8.0"
  echo "unmodified when you build it: the binary under Apache-2.0, the BPF objects under the terms in Tetragon's"
  echo "\`bpf/COPYING\`. The licence texts and the source link are in the built image at"
  echo "\`/usr/share/doc/wardyn-sensor/tetragon/\`. Whoever publishes an image built from it conveys Tetragon."
} > "$tmp/NOTICES.md"

if [ "$mode" = "--fix" ]; then
  rm -rf "$TEXTS"; mkdir -p licenses
  cp -r "$tmp/out" "$TEXTS"
  mv "$tmp/NOTICES.md" "$NOTICES"
  echo "notices: regenerated $NOTICES and $TEXTS/"
  exit 0
fi

# --check: regenerate into place, then let the caller's git status catch drift.
rm -rf "$TEXTS"; mkdir -p licenses
cp -r "$tmp/out" "$TEXTS"
mv "$tmp/NOTICES.md" "$NOTICES"

# go-licenses picks a /vN module's licence URL online (a HEAD on <dir>/vN/go.mod, dropping /vN when that request
# fails), so a GitHub outage flips that one path segment. Drift that is only that flip is not drift.
notices_vnorm() { sed -E 's#/v[0-9]+/(LICEN[CS]E[^ |]*) \|#/\1 |#g'; }
if [ -z "$(git status --porcelain --untracked-files=all -- "$TEXTS")" ] &&
   cmp -s <(git show :"$NOTICES" | notices_vnorm) <(notices_vnorm < "$NOTICES"); then
  git checkout -- "$NOTICES"
fi

# git status, NOT git diff: `git diff` cannot see untracked files, so a brand-new
# dependency's brand-new licence text would produce a GREEN gate. That single case
# is the entire reason this gate exists.
drift=$(git status --porcelain --untracked-files=all -- "$NOTICES" "$TEXTS")
if [ -n "$drift" ]; then
  echo "ERROR: third-party notices are out of date. Run: make notices ARGS=fix"
  echo "$drift"
  git diff --stat -- "$NOTICES" "$TEXTS"
  git diff -U0 -- "$NOTICES" | head -n 200 || true
  if [ -s "$tmp/go-licenses.err" ]; then
    echo "go-licenses stderr:"
    head -n 100 "$tmp/go-licenses.err"
  fi
  exit 1
fi
echo "notices: up to date ($(grep -c '^| `' "$NOTICES") entries)"
