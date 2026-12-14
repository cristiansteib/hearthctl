# Disposable systemd host for end-to-end tests (stands in for a Raspberry Pi OS / Debian box).
FROM debian:bookworm-slim
ENV container=docker DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends systemd systemd-sysv dbus ca-certificates curl openssl sudo python3 procps iproute2 binutils \
 && rm -rf /var/lib/apt/lists/* \
 && useradd -m -s /bin/bash alice \
 && systemctl mask getty.target console-getty.service systemd-firstboot.service systemd-udevd.service
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
