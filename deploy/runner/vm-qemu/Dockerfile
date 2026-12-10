# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# The host side of a Linux VM sandbox (machine_kind=linux_vm): QEMU/KVM, qemu-img, virtiofsd and
# mke2fs; and of a Windows VM sandbox (machine_kind=windows_vm): UEFI firmware (ovmf) and a software
# TPM (swtpm). wardyn-runnerd starts every container from this image itself, unprivileged:
#   --user <runner uid> --group-add <kvm gid> --device /dev/kvm --cap-drop ALL
#   --security-opt no-new-privileges --network none --read-only
# so the image holds no setuid helper the runner relies on, and no network tool.
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
RUN set -eu; export DEBIAN_FRONTEND=noninteractive; apt-get update; \
    apt-get install -y --no-install-recommends qemu-system-x86 qemu-utils virtiofsd e2fsprogs libarchive13t64 tar ovmf swtpm; \
    apt-get clean; rm -rf /var/lib/apt/lists/*
COPY deploy/runner/vm-qemu/wardyn-vm-image /usr/local/bin/wardyn-vm-image
COPY deploy/runner/vm-qemu/wardyn-winvm-disk /usr/local/bin/wardyn-winvm-disk
USER 65532:65532
