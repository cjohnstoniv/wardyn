# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# The reference guest image of a Linux VM sandbox (machine_kind=linux_vm): an ordinary OCI image
# that wardyn-runnerd converts to an ext4 disk and boots under QEMU/KVM. No desktop. The image
# contract it meets (docs/operations/linux-vm-sandboxes.md): one /boot/vmlinuz-* and /boot/initrd.img-*, root
# on /dev/vda, systemd, qemu-guest-agent, the Wardyn guest agent with its unit, the CA install unit,
# the agent user (uid 1000, home /home/agent), and /usr/lib/openssh/sftp-server for folder syncs.
# No swap and no zram (#2972): the guest agent refuses to initialise a guest with any swap on, because
# the desktop's sign-in store (keychain and browser profiles) is a tmpfs that must stay in memory.
# The in-guest kernel sensor is optional in the contract: an image without it records "absent".
# Bump with deploy/compose/docker-compose.yaml's tetragon pin, and refresh third_party/tetragon/ from the same tag.
FROM quay.io/cilium/tetragon:v1.8.0@sha256:5ed9088a1582131d71b06c98e0d549a37a71ae63ab13aabefc7a47553c822a9d AS tetragon
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS builder
WORKDIR /build
ENV GOTOOLCHAIN=local
ARG GOPROXY=
ENV GOPROXY=${GOPROXY}
COPY go.mod go.sum ./
RUN for i in 1 2 3; do go mod download && break; [ "$i" -lt 3 ] || exit 1; sleep $((i*5)); done
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o /out/wardyn-guest-agent ./cmd/wardyn-guest-agent
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o /out/wardyn-tetragon-ingest ./cmd/wardyn-tetragon-ingest

FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
# No console login (the serial console is the runner's log). The NIC is addressed as the network relay
# expects (10-wardyn-link.network, wardyn-resolv.service).
RUN set -eu; export DEBIAN_FRONTEND=noninteractive; apt-get update; \
    apt-get install -y --no-install-recommends linux-image-amd64 initramfs-tools systemd systemd-sysv udev \
      qemu-guest-agent util-linux-extra ca-certificates bash procps openssh-sftp-server; \
    apt-get clean; rm -rf /var/lib/apt/lists/*; \
    printf 'qemu_fw_cfg\n' > /etc/modules-load.d/wardyn.conf; \
    systemctl mask getty@.service serial-getty@.service systemd-networkd-wait-online.service
COPY --from=builder /out/wardyn-guest-agent /usr/local/bin/wardyn-guest-agent
COPY --from=tetragon /usr/bin/tetragon /usr/local/lib/wardyn-sensor/tetragon
COPY --from=tetragon /var/lib/tetragon/ /usr/local/lib/wardyn-sensor/bpf/
COPY --from=builder /out/wardyn-tetragon-ingest /usr/local/lib/wardyn-sensor/wardyn-tetragon-ingest
COPY deploy/compose/tetragon-policies/wardyn-groundtruth.yaml /usr/local/lib/wardyn-sensor/policies/wardyn-groundtruth.yaml
RUN chown -R root:root /usr/local/lib/wardyn-sensor && chmod 0700 /usr/local/lib/wardyn-sensor
COPY deploy/images/vm-linux/third_party/tetragon/ /usr/share/doc/wardyn-sensor/tetragon/
COPY deploy/images/vm-linux/wardyn-guest-agent.service deploy/images/vm-linux/wardyn-ca.service deploy/images/vm-linux/wardyn-resolv.service /etc/systemd/system/
COPY deploy/images/vm-linux/wardyn-ca /usr/local/sbin/wardyn-ca
COPY deploy/images/vm-linux/10-wardyn-link.network /etc/systemd/network/10-wardyn-link.network
# The agent user, as an agent image has it; the drive root exists for a later managed drive.
RUN useradd -m -u 1000 -U -s /bin/bash agent \
 && mkdir -p /home/agent/work /home/agent/drive \
 && chown -R agent:agent /home/agent
RUN systemctl enable wardyn-guest-agent.service wardyn-ca.service wardyn-resolv.service systemd-networkd.service
