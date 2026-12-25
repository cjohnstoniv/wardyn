## Images tagged after the ones the tables name

The tables above were taken from the tag their headings name, and no table in
this file was taken from a newer one. This offer covers an image published at a
newer tag on the same terms: read its package versions from the image itself, or
request source.

## Intermediate tags 0.10.0 through 0.11.2-rc.2, not individually re-scanned (still pullable)

The images above were published at 0.10.0, at every 0.10.x patch through 0.10.6,
at every 0.11.0 release candidate, at 0.11.0, at 0.11.1-rc.1, at 0.11.1 and at
0.11.2-rc.1 and rc.2, and those tags are still pullable. The tables above are
amd64 scans of the 0.11.2-rc.3 published images. The previous tables (the
0.11.1-rc.1 scan) are recorded at the v0.11.2-rc.3 tag
(`git show v0.11.2-rc.3:deploy/images/THIRD-PARTY-GPL.md`), the 0.11.0-rc.14 scan
at the v0.11.1-rc.1 tag (`git show v0.11.1-rc.1:deploy/images/THIRD-PARTY-GPL.md`),
and the 0.10.0 scan, with the asciinema modification notes added at 0.10.1, at the
v0.11.0-rc.14 tag (`git show v0.11.0-rc.14:deploy/images/THIRD-PARTY-GPL.md`).
No scan shows which package versions an image published at an intermediate
tag, or for another platform, carries. For an intermediate tag, consult its image SBOM for the scanned
platform. For another platform, scan that platform's manifest digest or request
source. The corresponding-source obligation for those tags is
discharged the same way as for the tags above: `https://snapshot.debian.org`
pinned to each package's own version, or `apt-get source <package>` on a trixie
host. The offer for them stands while the tags remain pullable, and for three
years after the last copy is conveyed.

## Intermediate tags 0.9.4 through 0.10.0-rc.26, not individually re-scanned (still pullable)

The images above were published at 0.9.4 and at every 0.10.0 release candidate,
and those tags are still pullable. The 0.10.0 scan that covered them is recorded at
the v0.11.0-rc.14 tag (see the section above).
`agent-novnc-signin` was first published at 0.10.0-rc.1;
the other images were published at each of these tags. The previous tables (the
0.9.4 scan, with a pre-publication scan of `agent-novnc-signin`) are recorded at
the v0.10.0 tag (`git show v0.10.0:deploy/images/THIRD-PARTY-GPL.md`). The
corresponding-source obligation for those tags is discharged the same way as for
the tags above: `https://snapshot.debian.org` pinned to each package's own
version, or `apt-get source <package>` on a trixie host. No table in this file
shows which package versions an image published at an intermediate tag carries:
read them from the image itself, or request source. The offer for them stands
while the tags remain pullable, and for three years after the last copy is
conveyed.

## Intermediate tags 0.7.8 through 0.9.3, not individually re-scanned (still pullable)

The images above, other than `agent-novnc-signin` (first published at 0.10.0-rc.1),
were published at every tag from 0.7.8 through 0.9.3, and those
tags are still pullable. The 0.9.4 scan that covered them is recorded at the
v0.10.0 tag (see the section above). The tables before it (the 0.8.2 and 0.8.3
scans, the last full scans before 0.9.4) are
recorded at commit `1cf4815a3` (`git show
1cf4815a3:deploy/images/THIRD-PARTY-GPL.md`). The corresponding-source
obligation for those tags is discharged the same way as for the tags above:
`https://snapshot.debian.org` pinned to each package's own version, or
`apt-get source <package>` on a trixie host. No table in this file shows which
package versions an image published at an intermediate tag carries: read them
from the image itself, or request source. The offer for them stands while the
tags remain pullable, and for three years after the last copy is conveyed.

## Intermediate tags 0.6.6 through 0.7.7, not individually re-scanned (still pullable)

`wardynd`, `wardyn-proxy`, `agent-base`, `agent-codex-cli` and `agent-aws-sso`
were tagged and published at every one of 0.6.6 through 0.7.7 (all still
pullable — `gh api .../packages/container/agent-base/versions` lists them),
but this file was not regenerated for any of them; the last full scan before
the 0.7.8 scan was 0.6.6, recorded at commit
`9eaeca03` (`deploy/images/THIRD-PARTY-GPL.md` at that revision — `git show
9eaeca03:deploy/images/THIRD-PARTY-GPL.md`). Comparing that 0.6.6 snapshot
against the 0.7.8 scan, package-name-for-package-name, per
image: no component was dropped between the two, and the only version-string
changes are `libevent-core-2.1-7` (`agent-base`/`agent-codex-cli`/
`agent-aws-sso`) gaining a `+deb12u1` point release, `ca-certificates`
appearing in `wardynd`/`wardyn-proxy` (it was not flagged GPL/LGPL in the
0.6.6 scan), and `agent-aws-sso` additionally carrying `libevent-core-2.1-7`
and `libutempter0`. The corresponding-source obligation for 0.6.6 through
0.7.7 is discharged the same way as 0.7.8's: `https://snapshot.debian.org`
pinned to each package's own version. No per-tag table was generated, and this
note does not show which versions a given tag carries: read them from the image
itself, or request source.

Unlike the section below, these tags have not been withdrawn: per the header's
own rule (this offer stands while an image remains pullable, and for three
years after the last copy of it is conveyed), the offer for 0.6.6 through
0.7.7 stands now because the tags are still pullable — not under the
"conveyance has ceased" rule that governs the withdrawn and removed artifacts
that follow. (added 2026-09-21)

## Previously conveyed, no longer published

Offers in this section cover copies conveyed while the listed tags were
pullable. Conveyance has ceased for all of them; each offer stands for three
years after the last conveyance. This section is frozen text — the artifacts it
covers no longer exist to re-scan — and must be retained until every window
below has lapsed.

### Withdrawn release tags of the current images (offer stands until at least 2029-08-30)

Tags of `wardynd`, `wardyn-proxy`, `agent-base`, `agent-codex-cli`, and
`agent-aws-sso` other than the current release — 0.5.0 through 0.6.5, plus CI
`sha-*` tags — were withdrawn from GHCR on 2026-08-30. The GPL/LGPL package
sets they carried are recoverable from the repository history at each release
tag (this file's copy at that tag where present, else the tag's digest-pinned
base images). Copies pulled before withdrawal keep their offer until at least
2029-08-30.

### `ghcr.io/cjohnstoniv/agent-claude-code` 0.5.0 and 0.6.0 (offer stands until at least 2029-08-30)

`agent-claude-code` was published through 0.6.0 and is no longer built by the
release workflow (`agent-base` ships in its place). Its GHCR package was
removed on 2026-08-30, which ended conveyance; copies pulled before then were
conveyed, so the offers below stand until at least 2029-08-30 — three years
after the last conveyance.

### `ghcr.io/cjohnstoniv/agent-claude-code:0.5.0`

96 package(s) carrying a GPL or LGPL term.

| package | version | licence | type |
|---|---|---|---|
| `adduser` | 3.134 | GPL-2, GPL-2+ | deb |
| `apt` | 2.6.1 | BSD-3-clause, Expat, GPL-2, GPL-2+ | deb |
| `asciinema` | 2.2.0 | GNU GPLv3 | python |
| `asciinema` | 2.2.0-1 | GPL-3, GPL-3+ | deb |
| `base-passwd` | 3.6.1 | GPL-2, public-domain | deb |
| `bash` | 5.2.15-2+b13 | BSD-4-clause-UC, GFDL-1.3, GFDL-NIV-1.3, GPL-2, GPL-2+, GPL-3, GPL-3+, Latex2e, MIT-like, permissive | deb |
| `bsdutils` | 1:2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `ca-certificates` | 20250419~deb12u1 | GPL-2, GPL-2+, MPL-2.0 | deb |
| `coreutils` | 9.1-1 | BSD-4-clause-UC, FSFULLR, GFDL-1.3, GFDL-NIV-1.3, GPL-3, GPL-3+, ISC | deb |
| `corkscrew` | 2.0-14 | GPL-2, GPL-2+ | deb |
| `curl` | 7.88.1-10+deb12u15 | BSD-3-Clause, BSD-3-clause, BSD-4-Clause-UC, FSFULLR, GPL-2, GPL-2+, GPL-3+, ISC, OLDAP-2.8, X11, curl | deb |
| `dash` | 0.5.12-2 | BSD-3-Clause, BSD-3-clause, GPL-2, GPL-2+, public-domain | deb |
| `debianutils` | 5.7-0.5~deb12u1 | GPL-2, GPL-2+, SMAIL-GPL, public-domain | deb |
| `diffutils` | 1:3.8-4 | FSFAP, FSFULLR, GFDL-1.3, GFDL-NIV-1.3, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-2, LGPL-2.0+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3.0+, X11, public-domain | deb |
| `dpkg` | 1.21.23 | BSD-2-clause, GPL-2, GPL-2+, public-domain-s-s-d | deb |
| `e2fsprogs` | 1.47.0-2+b2 | Apache-2, Apache-2.0, BSD-3-Clause, GPL, GPL-2, GPL-2+, ISC, Kazlib, LGPL-2, Latex2e | deb |
| `findutils` | 4.9.0-4 | BSD-3-clause, FSFAP, FSFULLR, GFDL-1.3, GFDL-NIV-1.3+, GPL, GPL-2, GPL-2+, GPL-3, GPL-3+, ISC, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, X11, public-domain | deb |
| `git` | 1:2.39.5-0+deb12u3 | Apache-2.0, Artistic, BSD-3-clause, Boost, EDL-1.0, Expat, GPL, GPL-1+, GPL-2, GPL-2+, ISC, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, Zlib, dlmalloc, mingw-runtime | deb |
| `git-man` | 1:2.39.5-0+deb12u3 | Apache-2.0, Artistic, BSD-3-clause, Boost, EDL-1.0, Expat, GPL, GPL-1+, GPL-2, GPL-2+, ISC, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, Zlib, dlmalloc, mingw-runtime | deb |
| `gpgv` | 2.2.40-1.1+deb12u2 | BSD-3-clause, CC0-1.0, Expat, GPL-3, GPL-3+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, RFC-Reference, TinySCHEME, permissive | deb |
| `grep` | 3.8-5 | GPL-3, GPL-3+ | deb |
| `gzip` | 1.12-1 | FSF-manpages, GFDL-1.3+-no-invariant, GFDL-3, GPL-3, GPL-3+ | deb |
| `hostname` | 3.23+nmu1 | GPL-2 | deb |
| `init-system-helpers` | 1.65.2+deb12u1 | BSD-3-clause, GPL-2, GPL-2+ | deb |
| `libacl1` | 2.3.1-3 | GPL-2, GPL-2+, LGPL-2+, LGPL-2.1 | deb |
| `libapt-pkg6.0` | 2.6.1 | BSD-3-clause, Expat, GPL-2, GPL-2+ | deb |
| `libattr1` | 1:2.5.1-4 | GPL-2, GPL-2+, LGPL-2+, LGPL-2.1 | deb |
| `libaudit-common` | 1:3.0.9-1 | GPL-1, GPL-2, LGPL-2.1 | deb |
| `libaudit1` | 1:3.0.9-1 | GPL-1, GPL-2, LGPL-2.1 | deb |
| `libblkid1` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `libbz2-1.0` | 1.0.8-5+b1 | BSD-variant, GPL-2 | deb |
| `libcap-ng0` | 0.8.3-1+b3 | GPL-2, GPL-2+, GPL-3, LGPL-2.1, LGPL-2.1+ | deb |
| `libcap2` | 1:2.66-4+deb12u3+b1 | BSD-3-clause, GPL-2, GPL-2+ | deb |
| `libcom-err2` | 1.47.0-2+b2 | Apache-2, Apache-2.0, BSD-3-Clause, GPL, GPL-2, GPL-2+, ISC, Kazlib, LGPL-2, Latex2e | deb |
| `libcurl3-gnutls` | 7.88.1-10+deb12u15 | BSD-3-Clause, BSD-3-clause, BSD-4-Clause-UC, FSFULLR, GPL-2, GPL-2+, GPL-3+, ISC, OLDAP-2.8, X11, curl | deb |
| `libcurl4` | 7.88.1-10+deb12u15 | BSD-3-Clause, BSD-3-clause, BSD-4-Clause-UC, FSFULLR, GPL-2, GPL-2+, GPL-3+, ISC, OLDAP-2.8, X11, curl | deb |
| `libdb5.3` | 5.3.28+dfsg2-1 | Artistic, BSD-3-clause, BSD-3-clause-fjord, GPL, GPL-3, MIT-old, Ms-PL, Sleepycat, TCL-like, X11, zlib | deb |
| `libdebconfclient0` | 0.270 | BSD-2-Clause, BSD-2-clause, GPL-2, GPL-2+ | deb |
| `liberror-perl` | 0.17029-2 | Artistic, GPL-1, GPL-1+, MIT/X11 | deb |
| `libevent-core-2.1-7` | 2.1.12-stable-8 | BSD-2-clause, BSD-3-clause, BSL, Expat, FSFUL, FSFULLR, FSFULLR-No-Warranty, GPL-2, GPL-2+, GPL-3, GPL-3+, ISC, curl | deb |
| `libext2fs2` | 1.47.0-2+b2 | Apache-2, Apache-2.0, BSD-3-Clause, GPL, GPL-2, GPL-2+, ISC, Kazlib, LGPL-2, Latex2e | deb |
| `libffi8` | 3.4.4-1 | Expat, GPL, GPL-2+, GPL-3+, MPL-1.1, X11, public-domain | deb |
| `libgdbm-compat4` | 1.23-3 | GFDL-NIV-1.3+, GPL-2, GPL-2+, GPL-3, GPL-3+ | deb |
| `libgdbm6` | 1.23-3 | GFDL-NIV-1.3+, GPL-2, GPL-2+, GPL-3, GPL-3+ | deb |
| `libgmp10` | 2:6.2.1+dfsg1-1.1 | GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-3, LGPL-3+ | deb |
| `libgpg-error0` | 1.46-1 | BSD-3-clause, GPL-3, GPL-3+, LGPL-2.1, LGPL-2.1+, g10-permissive | deb |
| `libhogweed6` | 3.8.1-2 | Expat, GAP, GPL, GPL-2, GPL-2+, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-3+, public-domain | deb |
| `libidn2-0` | 2.3.3-1+b1 | GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-3, LGPL-3+, Unicode | deb |
| `libkeyutils1` | 1.6.3-2 | GPL-2, GPL-2+, LGPL-2, LGPL-2+ | deb |
| `libldap-2.5-0` | 2.5.13+dfsg-5 | BSD-3-clause, BSD-3-clause-California, BSD-3-clause-variant, BSD-4-clause-California, Beerware, Expat, Expat-ISC, Expat-UNM, F5, FSF-unlimited, GPL-2, GPL-2+, GPL-3, GPL-3+, JCG, MIT-XC, NeoSoft-permissive, OpenLDAP-2.8, UMich, public-domain | deb |
| `liblz4-1` | 1.9.4-1 | BSD-2-clause, GPL-2, GPL-2+ | deb |
| `liblzma5` | 5.4.1-1+deb12u1 | Autoconf, GPL-2, GPL-2+, GPL-3, LGPL-2, LGPL-2.1, LGPL-2.1+, PD, PD-debian, config-h, noderivs, permissive-fsf, permissive-nowarranty, probably-PD | deb |
| `libmount1` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `libnettle8` | 3.8.1-2 | Expat, GAP, GPL, GPL-2, GPL-2+, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-3+, public-domain | deb |
| `libnghttp2-14` | 1.52.0-1+deb12u3 | BSD-2-clause, Expat, GPL-3, GPL-3+, MIT, all-permissive | deb |
| `libnsl2` | 1.3.0-2 | BSD-3-clause, GPL-2, GPL-2+-autoconf-exception, GPL-2+-libtool-exception, GPL-3, GPL-3+-autoconf-exception, LGPL-2.1, LGPL-2.1+, MIT, permissive-autoconf-m4, permissive-autoconf-m4-no-warranty, permissive-configure, permissive-fsf, permissive-makefile-in | deb |
| `libp11-kit0` | 0.24.1-2 | Apache-2.0, BSD-3-Clause, ISC, ISC+IBM, LGPL-2.1, LGPL-2.1+, permissive-like-automake-output, same-as-rest-of-p11kit | deb |
| `libpam-modules` | 1.5.2-6+deb12u2 | BSD-3-clause, BSD-tcp_wrappers, Beerware, GPL, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-2, LGPL-2+, public-domain | deb |
| `libpam-modules-bin` | 1.5.2-6+deb12u2 | BSD-3-clause, BSD-tcp_wrappers, Beerware, GPL, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-2, LGPL-2+, public-domain | deb |
| `libpam-runtime` | 1.5.2-6+deb12u2 | BSD-3-clause, BSD-tcp_wrappers, Beerware, GPL, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-2, LGPL-2+, public-domain | deb |
| `libpam0g` | 1.5.2-6+deb12u2 | BSD-3-clause, BSD-tcp_wrappers, Beerware, GPL, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-2, LGPL-2+, public-domain | deb |
| `libperl5.36` | 5.36.0-7+deb12u3 | Artistic, Artistic-2, Artistic-dist, BSD-3-clause, BSD-3-clause-GENERIC, BSD-3-clause-with-weird-numbering, BSD-4-clause-POWERDOG, BZIP, DONT-CHANGE-THE-GPL, Expat, GPL-1, GPL-1+, GPL-2, GPL-2+, GPL-3+-WITH-BISON-EXCEPTION, HSIEH-BSD, HSIEH-DERIVATIVE, LGPL-2.1, REGCOMP, REGCOMP,, RRA-KEEP-THIS-NOTICE, SDBM-PUBLIC-DOMAIN, TEXT-TABS, Unicode, ZLIB | deb |
| `libreadline8` | 8.2-1.3 | GFDL, GFDL-NIV-1.3+, GPL-2, GPL-2+, GPL-3, GPL-3+, ISC-no-attribution | deb |
| `libsasl2-2` | 2.1.28+dfsg-10 | BSD-2-clause, BSD-2.2-clause, BSD-3-clause, BSD-3-clause-JANET, BSD-3-clause-PADL, BSD-4-clause, BSD-4-clause-KTH, BSD-4-clause-UC, FSFULLR, GPL-3, GPL-3+, IBM-as-is, MIT-CMU, MIT-Export, MIT-OpenVision, OpenLDAP, OpenSSL, RSA-MD, SSLeay | deb |
| `libsasl2-modules-db` | 2.1.28+dfsg-10 | BSD-2-clause, BSD-2.2-clause, BSD-3-clause, BSD-3-clause-JANET, BSD-3-clause-PADL, BSD-4-clause, BSD-4-clause-KTH, BSD-4-clause-UC, FSFULLR, GPL-3, GPL-3+, IBM-as-is, MIT-CMU, MIT-Export, MIT-OpenVision, OpenLDAP, OpenSSL, RSA-MD, SSLeay | deb |
| `libseccomp2` | 2.5.4-1+deb12u1 | LGPL-2.1 | deb |
| `libsepol2` | 3.4-2.1 | GPL-2, GPL-2+, LGPL-2.1, LGPL-2.1+, Zlib | deb |
| `libsmartcols1` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `libsqlite3-0` | 3.40.1-2+deb12u2 | GPL-2, GPL-2+, public-domain | deb |
| `libss2` | 1.47.0-2+b2 | Apache-2, Apache-2.0, BSD-3-Clause, GPL, GPL-2, GPL-2+, ISC, Kazlib, LGPL-2, Latex2e | deb |
| `libssl3` | 3.0.20-1~deb12u2 | Apache-2.0, Artistic, GPL-1, GPL-1+ | deb |
| `libsystemd0` | 252.39-1~deb12u2 | CC0-1.0, Expat, GPL-2, GPL-2+, LGPL-2.1, LGPL-2.1+, public-domain | deb |
| `libtirpc-common` | 1.3.3+ds-1 | BSD-3-Clause, GPL-2, LGPL-2.1 | deb |
| `libtirpc3` | 1.3.3+ds-1 | BSD-3-Clause, GPL-2, LGPL-2.1 | deb |
| `libudev1` | 252.39-1~deb12u2 | CC0-1.0, Expat, GPL-2, GPL-2+, LGPL-2.1, LGPL-2.1+, public-domain | deb |
| `libunistring2` | 1.0-2 | FreeSoftware, GFDL-1.2, GFDL-1.2+, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-3, LGPL-3+, MIT | deb |
| `libutempter0` | 1.2.1-3 | BSD-2-Clause, LGPL-2.1 | deb |
| `libuuid1` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `libxxhash0` | 0.8.1-1 | BSD-2-clause, GPL-2 | deb |
| `libzstd1` | 1.5.4+dfsg2-5 | BSD-3-clause, Expat, GPL-2, zlib | deb |
| `login` | 1:4.13+dfsg1-1+deb12u2 | BSD-3-clause, GPL-1, GPL-2, GPL-2+, public-domain | deb |
| `logsave` | 1.47.0-2+b2 | Apache-2, Apache-2.0, BSD-3-Clause, GPL, GPL-2, GPL-2+, ISC, Kazlib, LGPL-2, Latex2e | deb |
| `mawk` | 1.3.4.20200120-3.1 | CC-BY-3.0, GPL-2, X11 | deb |
| `mount` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `openssl` | 3.0.20-1~deb12u2 | Apache-2.0, Artistic, GPL-1, GPL-1+ | deb |
| `passwd` | 1:4.13+dfsg1-1+deb12u2 | BSD-3-clause, GPL-1, GPL-2, GPL-2+, public-domain | deb |
| `perl` | 5.36.0-7+deb12u3 | Artistic, Artistic-2, Artistic-dist, BSD-3-clause, BSD-3-clause-GENERIC, BSD-3-clause-with-weird-numbering, BSD-4-clause-POWERDOG, BZIP, DONT-CHANGE-THE-GPL, Expat, GPL-1, GPL-1+, GPL-2, GPL-2+, GPL-3+-WITH-BISON-EXCEPTION, HSIEH-BSD, HSIEH-DERIVATIVE, LGPL-2.1, REGCOMP, REGCOMP,, RRA-KEEP-THIS-NOTICE, SDBM-PUBLIC-DOMAIN, TEXT-TABS, Unicode, ZLIB | deb |
| `perl-base` | 5.36.0-7+deb12u3 | Artistic, Artistic-2, Artistic-dist, BSD-3-clause, BSD-3-clause-GENERIC, BSD-3-clause-with-weird-numbering, BSD-4-clause-POWERDOG, BZIP, DONT-CHANGE-THE-GPL, Expat, GPL-1, GPL-1+, GPL-2, GPL-2+, GPL-3+-WITH-BISON-EXCEPTION, HSIEH-BSD, HSIEH-DERIVATIVE, LGPL-2.1, REGCOMP, REGCOMP,, RRA-KEEP-THIS-NOTICE, SDBM-PUBLIC-DOMAIN, TEXT-TABS, Unicode, ZLIB | deb |
| `perl-modules-5.36` | 5.36.0-7+deb12u3 | Artistic, Artistic-2, Artistic-dist, BSD-3-clause, BSD-3-clause-GENERIC, BSD-3-clause-with-weird-numbering, BSD-4-clause-POWERDOG, BZIP, DONT-CHANGE-THE-GPL, Expat, GPL-1, GPL-1+, GPL-2, GPL-2+, GPL-3+-WITH-BISON-EXCEPTION, HSIEH-BSD, HSIEH-DERIVATIVE, LGPL-2.1, REGCOMP, REGCOMP,, RRA-KEEP-THIS-NOTICE, SDBM-PUBLIC-DOMAIN, TEXT-TABS, Unicode, ZLIB | deb |
| `readline-common` | 8.2-1.3 | GFDL, GFDL-NIV-1.3+, GPL-2, GPL-2+, GPL-3, GPL-3+, ISC-no-attribution | deb |
| `sed` | 4.9-1+deb12u1 | BSD-4-clause-UC, BSL-1, GFDL-1.3, GFDL-NIV-1.3+, GPL-3, GPL-3+, ISC, X11, pcre | deb |
| `sysvinit-utils` | 3.06-4 | GPL-2, GPL-2.0, GPL-2.0+, GPL-3, GPL-3.0 | deb |
| `tar` | 1.34+dfsg-1.2+deb12u1 | GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-3, LGPL-3+ | deb |
| `usr-is-merged` | 37~deb12u1 | GPL-2, GPL-2+ | deb |
| `util-linux` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `util-linux-extra` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |

### `ghcr.io/cjohnstoniv/agent-claude-code:0.6.0`

96 package(s) carrying a GPL or LGPL term.

| package | version | licence | type |
|---|---|---|---|
| `adduser` | 3.134 | GPL-2, GPL-2+ | deb |
| `apt` | 2.6.1 | BSD-3-clause, Expat, GPL-2, GPL-2+ | deb |
| `asciinema` | 2.2.0 | GNU GPLv3 | python |
| `asciinema` | 2.2.0-1 | GPL-3, GPL-3+ | deb |
| `base-passwd` | 3.6.1 | GPL-2, public-domain | deb |
| `bash` | 5.2.15-2+b13 | BSD-4-clause-UC, GFDL-1.3, GFDL-NIV-1.3, GPL-2, GPL-2+, GPL-3, GPL-3+, Latex2e, MIT-like, permissive | deb |
| `bsdutils` | 1:2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `ca-certificates` | 20250419~deb12u1 | GPL-2, GPL-2+, MPL-2.0 | deb |
| `coreutils` | 9.1-1 | BSD-4-clause-UC, FSFULLR, GFDL-1.3, GFDL-NIV-1.3, GPL-3, GPL-3+, ISC | deb |
| `corkscrew` | 2.0-14 | GPL-2, GPL-2+ | deb |
| `curl` | 7.88.1-10+deb12u15 | BSD-3-Clause, BSD-3-clause, BSD-4-Clause-UC, FSFULLR, GPL-2, GPL-2+, GPL-3+, ISC, OLDAP-2.8, X11, curl | deb |
| `dash` | 0.5.12-2 | BSD-3-Clause, BSD-3-clause, GPL-2, GPL-2+, public-domain | deb |
| `debianutils` | 5.7-0.5~deb12u1 | GPL-2, GPL-2+, SMAIL-GPL, public-domain | deb |
| `diffutils` | 1:3.8-4 | FSFAP, FSFULLR, GFDL-1.3, GFDL-NIV-1.3, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-2, LGPL-2.0+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3.0+, X11, public-domain | deb |
| `dpkg` | 1.21.23 | BSD-2-clause, GPL-2, GPL-2+, public-domain-s-s-d | deb |
| `e2fsprogs` | 1.47.0-2+b2 | Apache-2, Apache-2.0, BSD-3-Clause, GPL, GPL-2, GPL-2+, ISC, Kazlib, LGPL-2, Latex2e | deb |
| `findutils` | 4.9.0-4 | BSD-3-clause, FSFAP, FSFULLR, GFDL-1.3, GFDL-NIV-1.3+, GPL, GPL-2, GPL-2+, GPL-3, GPL-3+, ISC, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, X11, public-domain | deb |
| `git` | 1:2.39.5-0+deb12u3 | Apache-2.0, Artistic, BSD-3-clause, Boost, EDL-1.0, Expat, GPL, GPL-1+, GPL-2, GPL-2+, ISC, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, Zlib, dlmalloc, mingw-runtime | deb |
| `git-man` | 1:2.39.5-0+deb12u3 | Apache-2.0, Artistic, BSD-3-clause, Boost, EDL-1.0, Expat, GPL, GPL-1+, GPL-2, GPL-2+, ISC, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, Zlib, dlmalloc, mingw-runtime | deb |
| `gpgv` | 2.2.40-1.1+deb12u2 | BSD-3-clause, CC0-1.0, Expat, GPL-3, GPL-3+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, RFC-Reference, TinySCHEME, permissive | deb |
| `grep` | 3.8-5 | GPL-3, GPL-3+ | deb |
| `gzip` | 1.12-1 | FSF-manpages, GFDL-1.3+-no-invariant, GFDL-3, GPL-3, GPL-3+ | deb |
| `hostname` | 3.23+nmu1 | GPL-2 | deb |
| `init-system-helpers` | 1.65.2+deb12u1 | BSD-3-clause, GPL-2, GPL-2+ | deb |
| `libacl1` | 2.3.1-3 | GPL-2, GPL-2+, LGPL-2+, LGPL-2.1 | deb |
| `libapt-pkg6.0` | 2.6.1 | BSD-3-clause, Expat, GPL-2, GPL-2+ | deb |
| `libattr1` | 1:2.5.1-4 | GPL-2, GPL-2+, LGPL-2+, LGPL-2.1 | deb |
| `libaudit-common` | 1:3.0.9-1 | GPL-1, GPL-2, LGPL-2.1 | deb |
| `libaudit1` | 1:3.0.9-1 | GPL-1, GPL-2, LGPL-2.1 | deb |
| `libblkid1` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `libbz2-1.0` | 1.0.8-5+b1 | BSD-variant, GPL-2 | deb |
| `libcap-ng0` | 0.8.3-1+b3 | GPL-2, GPL-2+, GPL-3, LGPL-2.1, LGPL-2.1+ | deb |
| `libcap2` | 1:2.66-4+deb12u3+b1 | BSD-3-clause, GPL-2, GPL-2+ | deb |
| `libcom-err2` | 1.47.0-2+b2 | Apache-2, Apache-2.0, BSD-3-Clause, GPL, GPL-2, GPL-2+, ISC, Kazlib, LGPL-2, Latex2e | deb |
| `libcurl3-gnutls` | 7.88.1-10+deb12u15 | BSD-3-Clause, BSD-3-clause, BSD-4-Clause-UC, FSFULLR, GPL-2, GPL-2+, GPL-3+, ISC, OLDAP-2.8, X11, curl | deb |
| `libcurl4` | 7.88.1-10+deb12u15 | BSD-3-Clause, BSD-3-clause, BSD-4-Clause-UC, FSFULLR, GPL-2, GPL-2+, GPL-3+, ISC, OLDAP-2.8, X11, curl | deb |
| `libdb5.3` | 5.3.28+dfsg2-1 | Artistic, BSD-3-clause, BSD-3-clause-fjord, GPL, GPL-3, MIT-old, Ms-PL, Sleepycat, TCL-like, X11, zlib | deb |
| `libdebconfclient0` | 0.270 | BSD-2-Clause, BSD-2-clause, GPL-2, GPL-2+ | deb |
| `liberror-perl` | 0.17029-2 | Artistic, GPL-1, GPL-1+, MIT/X11 | deb |
| `libevent-core-2.1-7` | 2.1.12-stable-8 | BSD-2-clause, BSD-3-clause, BSL, Expat, FSFUL, FSFULLR, FSFULLR-No-Warranty, GPL-2, GPL-2+, GPL-3, GPL-3+, ISC, curl | deb |
| `libext2fs2` | 1.47.0-2+b2 | Apache-2, Apache-2.0, BSD-3-Clause, GPL, GPL-2, GPL-2+, ISC, Kazlib, LGPL-2, Latex2e | deb |
| `libffi8` | 3.4.4-1 | Expat, GPL, GPL-2+, GPL-3+, MPL-1.1, X11, public-domain | deb |
| `libgdbm-compat4` | 1.23-3 | GFDL-NIV-1.3+, GPL-2, GPL-2+, GPL-3, GPL-3+ | deb |
| `libgdbm6` | 1.23-3 | GFDL-NIV-1.3+, GPL-2, GPL-2+, GPL-3, GPL-3+ | deb |
| `libgmp10` | 2:6.2.1+dfsg1-1.1 | GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-3, LGPL-3+ | deb |
| `libgpg-error0` | 1.46-1 | BSD-3-clause, GPL-3, GPL-3+, LGPL-2.1, LGPL-2.1+, g10-permissive | deb |
| `libhogweed6` | 3.8.1-2 | Expat, GAP, GPL, GPL-2, GPL-2+, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-3+, public-domain | deb |
| `libidn2-0` | 2.3.3-1+b1 | GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-3, LGPL-3+, Unicode | deb |
| `libkeyutils1` | 1.6.3-2 | GPL-2, GPL-2+, LGPL-2, LGPL-2+ | deb |
| `libldap-2.5-0` | 2.5.13+dfsg-5 | BSD-3-clause, BSD-3-clause-California, BSD-3-clause-variant, BSD-4-clause-California, Beerware, Expat, Expat-ISC, Expat-UNM, F5, FSF-unlimited, GPL-2, GPL-2+, GPL-3, GPL-3+, JCG, MIT-XC, NeoSoft-permissive, OpenLDAP-2.8, UMich, public-domain | deb |
| `liblz4-1` | 1.9.4-1 | BSD-2-clause, GPL-2, GPL-2+ | deb |
| `liblzma5` | 5.4.1-1+deb12u1 | Autoconf, GPL-2, GPL-2+, GPL-3, LGPL-2, LGPL-2.1, LGPL-2.1+, PD, PD-debian, config-h, noderivs, permissive-fsf, permissive-nowarranty, probably-PD | deb |
| `libmount1` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `libnettle8` | 3.8.1-2 | Expat, GAP, GPL, GPL-2, GPL-2+, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-3+, public-domain | deb |
| `libnghttp2-14` | 1.52.0-1+deb12u3 | BSD-2-clause, Expat, GPL-3, GPL-3+, MIT, all-permissive | deb |
| `libnsl2` | 1.3.0-2 | BSD-3-clause, GPL-2, GPL-2+-autoconf-exception, GPL-2+-libtool-exception, GPL-3, GPL-3+-autoconf-exception, LGPL-2.1, LGPL-2.1+, MIT, permissive-autoconf-m4, permissive-autoconf-m4-no-warranty, permissive-configure, permissive-fsf, permissive-makefile-in | deb |
| `libp11-kit0` | 0.24.1-2 | Apache-2.0, BSD-3-Clause, ISC, ISC+IBM, LGPL-2.1, LGPL-2.1+, permissive-like-automake-output, same-as-rest-of-p11kit | deb |
| `libpam-modules` | 1.5.2-6+deb12u2 | BSD-3-clause, BSD-tcp_wrappers, Beerware, GPL, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-2, LGPL-2+, public-domain | deb |
| `libpam-modules-bin` | 1.5.2-6+deb12u2 | BSD-3-clause, BSD-tcp_wrappers, Beerware, GPL, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-2, LGPL-2+, public-domain | deb |
| `libpam-runtime` | 1.5.2-6+deb12u2 | BSD-3-clause, BSD-tcp_wrappers, Beerware, GPL, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-2, LGPL-2+, public-domain | deb |
| `libpam0g` | 1.5.2-6+deb12u2 | BSD-3-clause, BSD-tcp_wrappers, Beerware, GPL, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-2, LGPL-2+, public-domain | deb |
| `libperl5.36` | 5.36.0-7+deb12u3 | Artistic, Artistic-2, Artistic-dist, BSD-3-clause, BSD-3-clause-GENERIC, BSD-3-clause-with-weird-numbering, BSD-4-clause-POWERDOG, BZIP, DONT-CHANGE-THE-GPL, Expat, GPL-1, GPL-1+, GPL-2, GPL-2+, GPL-3+-WITH-BISON-EXCEPTION, HSIEH-BSD, HSIEH-DERIVATIVE, LGPL-2.1, REGCOMP, REGCOMP,, RRA-KEEP-THIS-NOTICE, SDBM-PUBLIC-DOMAIN, TEXT-TABS, Unicode, ZLIB | deb |
| `libreadline8` | 8.2-1.3 | GFDL, GFDL-NIV-1.3+, GPL-2, GPL-2+, GPL-3, GPL-3+, ISC-no-attribution | deb |
| `libsasl2-2` | 2.1.28+dfsg-10 | BSD-2-clause, BSD-2.2-clause, BSD-3-clause, BSD-3-clause-JANET, BSD-3-clause-PADL, BSD-4-clause, BSD-4-clause-KTH, BSD-4-clause-UC, FSFULLR, GPL-3, GPL-3+, IBM-as-is, MIT-CMU, MIT-Export, MIT-OpenVision, OpenLDAP, OpenSSL, RSA-MD, SSLeay | deb |
| `libsasl2-modules-db` | 2.1.28+dfsg-10 | BSD-2-clause, BSD-2.2-clause, BSD-3-clause, BSD-3-clause-JANET, BSD-3-clause-PADL, BSD-4-clause, BSD-4-clause-KTH, BSD-4-clause-UC, FSFULLR, GPL-3, GPL-3+, IBM-as-is, MIT-CMU, MIT-Export, MIT-OpenVision, OpenLDAP, OpenSSL, RSA-MD, SSLeay | deb |
| `libseccomp2` | 2.5.4-1+deb12u1 | LGPL-2.1 | deb |
| `libsepol2` | 3.4-2.1 | GPL-2, GPL-2+, LGPL-2.1, LGPL-2.1+, Zlib | deb |
| `libsmartcols1` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `libsqlite3-0` | 3.40.1-2+deb12u2 | GPL-2, GPL-2+, public-domain | deb |
| `libss2` | 1.47.0-2+b2 | Apache-2, Apache-2.0, BSD-3-Clause, GPL, GPL-2, GPL-2+, ISC, Kazlib, LGPL-2, Latex2e | deb |
| `libssl3` | 3.0.20-1~deb12u2 | Apache-2.0, Artistic, GPL-1, GPL-1+ | deb |
| `libsystemd0` | 252.39-1~deb12u2 | CC0-1.0, Expat, GPL-2, GPL-2+, LGPL-2.1, LGPL-2.1+, public-domain | deb |
| `libtirpc-common` | 1.3.3+ds-1 | BSD-3-Clause, GPL-2, LGPL-2.1 | deb |
| `libtirpc3` | 1.3.3+ds-1 | BSD-3-Clause, GPL-2, LGPL-2.1 | deb |
| `libudev1` | 252.39-1~deb12u2 | CC0-1.0, Expat, GPL-2, GPL-2+, LGPL-2.1, LGPL-2.1+, public-domain | deb |
| `libunistring2` | 1.0-2 | FreeSoftware, GFDL-1.2, GFDL-1.2+, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-3, LGPL-3+, MIT | deb |
| `libutempter0` | 1.2.1-3 | BSD-2-Clause, LGPL-2.1 | deb |
| `libuuid1` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `libxxhash0` | 0.8.1-1 | BSD-2-clause, GPL-2 | deb |
| `libzstd1` | 1.5.4+dfsg2-5 | BSD-3-clause, Expat, GPL-2, zlib | deb |
| `login` | 1:4.13+dfsg1-1+deb12u2 | BSD-3-clause, GPL-1, GPL-2, GPL-2+, public-domain | deb |
| `logsave` | 1.47.0-2+b2 | Apache-2, Apache-2.0, BSD-3-Clause, GPL, GPL-2, GPL-2+, ISC, Kazlib, LGPL-2, Latex2e | deb |
| `mawk` | 1.3.4.20200120-3.1 | CC-BY-3.0, GPL-2, X11 | deb |
| `mount` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `openssl` | 3.0.20-1~deb12u2 | Apache-2.0, Artistic, GPL-1, GPL-1+ | deb |
| `passwd` | 1:4.13+dfsg1-1+deb12u2 | BSD-3-clause, GPL-1, GPL-2, GPL-2+, public-domain | deb |
| `perl` | 5.36.0-7+deb12u3 | Artistic, Artistic-2, Artistic-dist, BSD-3-clause, BSD-3-clause-GENERIC, BSD-3-clause-with-weird-numbering, BSD-4-clause-POWERDOG, BZIP, DONT-CHANGE-THE-GPL, Expat, GPL-1, GPL-1+, GPL-2, GPL-2+, GPL-3+-WITH-BISON-EXCEPTION, HSIEH-BSD, HSIEH-DERIVATIVE, LGPL-2.1, REGCOMP, REGCOMP,, RRA-KEEP-THIS-NOTICE, SDBM-PUBLIC-DOMAIN, TEXT-TABS, Unicode, ZLIB | deb |
| `perl-base` | 5.36.0-7+deb12u3 | Artistic, Artistic-2, Artistic-dist, BSD-3-clause, BSD-3-clause-GENERIC, BSD-3-clause-with-weird-numbering, BSD-4-clause-POWERDOG, BZIP, DONT-CHANGE-THE-GPL, Expat, GPL-1, GPL-1+, GPL-2, GPL-2+, GPL-3+-WITH-BISON-EXCEPTION, HSIEH-BSD, HSIEH-DERIVATIVE, LGPL-2.1, REGCOMP, REGCOMP,, RRA-KEEP-THIS-NOTICE, SDBM-PUBLIC-DOMAIN, TEXT-TABS, Unicode, ZLIB | deb |
| `perl-modules-5.36` | 5.36.0-7+deb12u3 | Artistic, Artistic-2, Artistic-dist, BSD-3-clause, BSD-3-clause-GENERIC, BSD-3-clause-with-weird-numbering, BSD-4-clause-POWERDOG, BZIP, DONT-CHANGE-THE-GPL, Expat, GPL-1, GPL-1+, GPL-2, GPL-2+, GPL-3+-WITH-BISON-EXCEPTION, HSIEH-BSD, HSIEH-DERIVATIVE, LGPL-2.1, REGCOMP, REGCOMP,, RRA-KEEP-THIS-NOTICE, SDBM-PUBLIC-DOMAIN, TEXT-TABS, Unicode, ZLIB | deb |
| `readline-common` | 8.2-1.3 | GFDL, GFDL-NIV-1.3+, GPL-2, GPL-2+, GPL-3, GPL-3+, ISC-no-attribution | deb |
| `sed` | 4.9-1+deb12u1 | BSD-4-clause-UC, BSL-1, GFDL-1.3, GFDL-NIV-1.3+, GPL-3, GPL-3+, ISC, X11, pcre | deb |
| `sysvinit-utils` | 3.06-4 | GPL-2, GPL-2.0, GPL-2.0+, GPL-3, GPL-3.0 | deb |
| `tar` | 1.34+dfsg-1.2+deb12u1 | GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL-3, LGPL-3+ | deb |
| `usr-is-merged` | 37~deb12u1 | GPL-2, GPL-2+ | deb |
| `util-linux` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
| `util-linux-extra` | 2.38.1-5+deb12u3 | BSD-3-clause, BSD-4-clause, BSLA, GPL-2, GPL-2+, GPL-3, GPL-3+, LGPL, LGPL-2, LGPL-2+, LGPL-2.1, LGPL-2.1+, LGPL-3, LGPL-3+, MIT, public-domain | deb |
