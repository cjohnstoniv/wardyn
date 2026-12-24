# wardyn/agent-novnc: agent-base plus a minimal X stack, so a run's policy can
# declare a "novnc" UI app (RunPolicySpec.ui_apps) and relay a real graphical
# desktop over the governed UI gateway (internal/api/uigateway.go) — no new
# substrate code and no new network path out of the sandbox, exactly like the
# code-server image beside it.
#
# BASE: `ARG BASE_IMAGE=wardyn/agent-base:local`, NOT agent-claude-code (which
# deploy/images/vscode also defaults away from, for the same reason). Deliberate,
# and the one design decision in this image:
#   * agent-base is the image contract with no vendor CLI, and it is what this
#     project actually PUBLISHES — agent-claude-code is a local build recipe
#     whose licence file ships in neither the image nor this repository.
#   * An X stack layered on node + npm + a vendor CLI is a materially different
#     size and CVE decision from one on the bare contract. A graphical desktop
#     already brings Xvfb, a window manager, x11vnc and websockify; adding a
#     language runtime it never uses is surface for nothing.
# Inheriting vscode's base would have been the path of least resistance and the
# wrong answer. A developer checkout that wants the vendor CLI reachable from
# this image overrides the default explicitly (build it first with
# `make agent-images-core`):
#   make agent-image-novnc BASE_IMAGE=wardyn/agent-claude-code:local
#
# IMAGE CONTRACT (deploy/images/README.md): inherited from agent-base. This
# stage adds no ENTRYPOINT and keeps USER agent (uid 1000).
ARG BASE_IMAGE=wardyn/agent-base:local

# libvncserver1 is Debian's source with two upstream patches for CVE-2026-157866: a viewer that names a pixel format
# whose depth and bits per pixel disagree overflows the Tight encoder's heap, and no Debian release has the fix. The
# "+wardyn1" version says the package is not Debian's; scripts/gpl-source-offer.sh reads this RUN and names it as
# modified. The build refuses once Debian's source no longer takes the patches: then drop this stage, its bind mount
# below and the .trivyignore entry. scripts/test-image-novnc.sh sends that pixel format.
FROM ${BASE_IMAGE} AS vncserver
USER root
COPY deploy/images/novnc/patches/ /patches/
WORKDIR /src
RUN set -eu; \
	export DEBIAN_FRONTEND=noninteractive; \
	sed -i 's/^Types: deb$/Types: deb-src deb/' /etc/apt/sources.list.d/debian.sources; \
	apt-get update; \
	apt-get install -y --no-install-recommends dpkg-dev fakeroot; \
	apt-get build-dep -y --no-install-recommends libvncserver; \
	apt-get source libvncserver; \
	cd libvncserver-*/; \
	for p in /patches/*.patch; do patch -p1 --fuzz=0 < "$p"; done; \
	sed -i '1s/(\([^)]*\))/(\1+wardyn1)/' debian/changelog; \
	DEB_BUILD_OPTIONS="nocheck nodoc parallel=$(nproc)" dpkg-buildpackage -b -uc -us; \
	mkdir /out; \
	cp ../libvncserver1_*+wardyn1_*.deb /out/libvncserver1.deb

FROM ${BASE_IMAGE}

# Published (release.yml's images-ui-sandbox job, #141). agent-base already
# carries these two COPYs, but scripts/check-image-pins.sh's licence-file gate
# reads each PUBLISHED Dockerfile's own text, not what an inherited layer
# happens to contain, so a published stage restates them. The licences label
# extends the inherited base expression with what THIS stage adds: x11vnc and
# procps (GPL-2.0-only), openbox (GPL-2.0-or-later), websockify (LGPL-3.0),
# noVNC (MPL-2.0), Xvfb/xterm (MIT/X11) — per-package copyright files are the
# source of each.
COPY LICENSE NOTICE THIRD-PARTY-NOTICES.md LICENSING.md /usr/share/doc/wardyn/
COPY licenses/texts/ /usr/share/doc/wardyn/licenses/
LABEL org.opencontainers.image.title="agent-novnc" \
      org.opencontainers.image.description="Wardyn agent image: agent-base plus an X/noVNC desktop stack" \
      org.opencontainers.image.licenses="Apache-2.0 AND GPL-3.0-or-later AND GPL-2.0-only AND GPL-2.0-or-later AND LGPL-3.0-or-later AND MPL-2.0 AND MIT" \
      org.opencontainers.image.source="https://github.com/cjohnstoniv/wardyn"

USER root

# PINNING, and why it differs from the vscode image's single tarball.
#
# vscode installs ONE upstream release tarball and sha256-verifies it. An X
# stack has no such artifact: Xvfb, the window manager, x11vnc and websockify
# are distro packages. So these packages are NOT pinned one by one: the install
# below names no versions (libvncserver1 is the one built above), and the Debian suite of the base image, itself pinned
# by agent-base's own FROM, is the only bound. That is a weaker guarantee than a
# checksummed tarball and it is stated rather than glossed: a rebuild after a
# Debian point release can pick up a new patch version of any of these.
#
# noVNC and websockify come from GitHub tarballs instead, sha256-verified the
# same way vscode's is, because Debian's noVNC lags badly.
#
# SIZE, MEASURED (not estimated) at an earlier build; novnc-signin/Dockerfile
# records a later, larger measurement of both images: agent-base is 655 MB, this image is 1.22 GB —
# a delta of ~565 MB, more than double the +~228 MiB the code-server layer costs.
# An X stack is simply expensive, and python3-numpy (websockify's fast path)
# plus the fonts openbox and xterm pull in are most of it.
#
# CEILING: if a change pushes this past ~1.4 GB, drop xterm and then openbox
# before raising it — a relayed app needs neither, they exist only so a first
# open is not an empty grey square, and they are the cheapest things to lose.
# Do NOT reach for a smaller base: agent-base is already the contract minimum.
RUN --mount=type=bind,from=vncserver,source=/out,target=/vncserver \
	set -eu; \
	export DEBIAN_FRONTEND=noninteractive; \
	apt-get update; \
	apt-get install -y --no-install-recommends \
		/vncserver/libvncserver1.deb \
		xvfb \
		x11vnc \
		openbox \
		xterm \
		python3-numpy \
		procps; \
	apt-get clean; \
	rm -rf /var/lib/apt/lists/*; \
	echo "installed the X stack (xvfb, x11vnc, openbox, xterm)"

# noVNC + websockify, pinned and sha256-verified — same bar as vscode's
# code-server tarball. A version bump means re-downloading, recomputing the
# sum, and updating both entries; a mismatch fails the build closed.
ARG NOVNC_VERSION=1.6.0
ARG WEBSOCKIFY_VERSION=0.13.0
RUN set -eu; \
	novnc_sum=5066103959ef4e9b10f37e5a148627360dd8414e4cf8a7db92bdbd022e728aaa; \
	wsock_sum=b6413e364efd04f3c92ec8c17747e3c4adc20157c2ef1c5d019a26d944a46df8; \
	curl -fsSL --retry 20 --retry-all-errors --retry-max-time 300 --retry-delay 10 --connect-timeout 20 "https://github.com/novnc/noVNC/archive/refs/tags/v${NOVNC_VERSION}.tar.gz" -o /tmp/novnc.tar.gz; \
	curl -fsSL --retry 20 --retry-all-errors --retry-max-time 300 --retry-delay 10 --connect-timeout 20 "https://github.com/novnc/websockify/archive/refs/tags/v${WEBSOCKIFY_VERSION}.tar.gz" -o /tmp/websockify.tar.gz; \
	echo "$novnc_sum  /tmp/novnc.tar.gz" | sha256sum -c -; \
	echo "$wsock_sum  /tmp/websockify.tar.gz" | sha256sum -c -; \
	mkdir -p /usr/local/lib/novnc /usr/local/lib/websockify; \
	tar -xzf /tmp/novnc.tar.gz -C /usr/local/lib/novnc --strip-components=1; \
	tar -xzf /tmp/websockify.tar.gz -C /usr/local/lib/websockify --strip-components=1; \
	rm -f /tmp/novnc.tar.gz /tmp/websockify.tar.gz; \
	ln -sf /usr/local/lib/novnc/vnc.html /usr/local/lib/novnc/index.html; \
	echo "installed noVNC ${NOVNC_VERSION} + websockify ${WEBSOCKIFY_VERSION}, checksum-verified"

# The launcher convention (deploy/images/README.md; docs/POLICIES.md
# `ui_apps[].name`): an app declared `"name": "novnc"` is started by exec'ing
# /usr/local/bin/wardyn-ui-novnc, on demand, no arguments, no tty.
COPY deploy/images/novnc/wardyn-ui-novnc /usr/local/bin/wardyn-ui-novnc
RUN chmod +x /usr/local/bin/wardyn-ui-novnc

USER agent

# No ENTRYPOINT/CMD override: agent-base's inherited `ENTRYPOINT [] CMD []`
# already satisfies the no-ENTRYPOINT contract.
