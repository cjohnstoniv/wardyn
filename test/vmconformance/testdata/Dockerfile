# The VM conformance suite's images (test/vmconformance): the hermetic origin
# and the QEMU guest (an Alpine virt kernel and a busybox initramfs whose /init
# runs vmprobe). Built by the suite itself from the repository root.
FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
ENV GOTOOLCHAIN=local CGO_ENABLED=0 GOOS=linux GOARCH=amd64
ARG GOPROXY=
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY go.mod go.sum ./
# Bounded retry of the module FETCH only (a proxy stream error is transient); go.sum still
# verifies every module, and no build or test step is ever retried.
RUN for i in 1 2 3; do go mod download && break; [ "$i" -lt 3 ] || exit 1; sleep $((i*5)); done
COPY . .
RUN go build -o /out/origin ./test/vmconformance/origin && go build -o /out/vmprobe ./test/vmconformance/vmprobe

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS guest
RUN apk add --no-cache linux-virt busybox-static cpio
COPY test/vmconformance/testdata/init /initrd/init
COPY --from=build /out/vmprobe /initrd/vmprobe
RUN set -eu; k=/lib/modules/$(ls /lib/modules); \
    mkdir -p /initrd/bin /initrd/lib /initrd/proc /initrd/sys /initrd/dev /out; \
    cp /bin/busybox.static /initrd/bin/busybox; \
    for m in net/core/failover drivers/net/net_failover drivers/net/virtio_net; do \
        gunzip -c "$k/kernel/$m.ko.gz" > "/initrd/lib/${m##*/}.ko"; \
    done; \
    chmod 0755 /initrd/init; \
    (cd /initrd && find . | cpio -o -H newc --quiet | gzip -9) > /out/initrd.gz; \
    cp /boot/vmlinuz-virt /out/vmlinuz

FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS vm
RUN apt-get update && apt-get install -y --no-install-recommends qemu-system-x86 && rm -rf /var/lib/apt/lists/*
COPY --from=guest /out/ /vm/
USER 65532:65532
ENTRYPOINT ["qemu-system-x86_64"]

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS origin
COPY --from=build /out/origin /origin
ENTRYPOINT ["/origin"]
