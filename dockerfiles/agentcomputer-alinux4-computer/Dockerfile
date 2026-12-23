# alibaba_cloud_linux_4_desktop: shared shell, code and headed browser environment.
#   noVNC  :6080  HTTPS + Basic auth -> websockify unix socket -> Xvnc unix socket
#   CDP    :9222  HTTPS + Bearer      -> Chrome 127.0.0.1:9223
#   MCP    :8931  HTTP + Bearer       -> Playwright MCP 127.0.0.1:8932
# Only nginx listens on non-loopback addresses.

ARG BASE_IMAGE=alibaba-cloud-linux-4-registry.cn-hangzhou.cr.aliyuncs.com/alinux4/alinux4:latest

# Alinux 4 ships liberation-sans-fonts but not the liberation-fonts metapackage that
# google-chrome-stable requires; build an empty package that provides it.
FROM ${BASE_IMAGE} AS font-shim
RUN dnf install -y --setopt=install_weak_deps=False rpm-build && dnf clean all
COPY build/chrome-font-shim.spec /tmp/chrome-font-shim.spec
RUN rpmbuild -bb --define "_topdir /tmp/rpmbuild" /tmp/chrome-font-shim.spec

FROM ${BASE_IMAGE}

ARG BASE_IMAGE
ARG NOVNC_VERSION=1.7.0
ARG NOVNC_SHA256=b1003a11b6e6e8d8f7f5e5586daae7f8ca651d8aee0aa155ff9ac841c48f52c6
ARG WEBSOCKIFY_VERSION=0.13.0
ARG PLAYWRIGHT_MCP_VERSION=0.0.83
ARG CHROME_VERSION=159.0.8154.58-1
ARG AGENT_DESKTOP_VERSION=1.3.1
# GitHub's release CDN drops long downloads from some networks; AGENT_DESKTOP_URL lets a builder
# serve the same release assets from a reachable mirror while the checksum check still applies.
ARG AGENT_DESKTOP_URL=https://github.com/vercel-labs/agent-desktop/releases/download

LABEL org.opencontainers.image.title="alibaba_cloud_linux_4_desktop" \
      org.opencontainers.image.description="Shared Agent Computer computer with Chrome, Playwright MCP, agent-desktop computer use and authenticated noVNC" \
      org.opencontainers.image.base.name="${BASE_IMAGE}"

# --- agent toolchain and the agentcomputer user -----------------------------------
RUN dnf install -y --setopt=install_weak_deps=False \
        ca-certificates \
        curl \
        diffutils \
        file \
        findutils \
        git \
        golang \
        gzip \
        iproute \
        iputils \
        jq \
        less \
        lsof \
        make \
        nodejs \
        npm \
        patch \
        procps-ng \
        python3 \
        python3-pip \
        shadow-utils \
        sudo \
        tar \
        tree \
        unzip \
        vim-minimal \
        wget \
        which \
        zip \
    && dnf clean all \
    && rm -rf /var/cache/dnf

# Alinux's pip.conf points at mirrors.aliyun.com, which can stall pip for hours on some networks;
# the default keeps that behaviour and lets builders pick a faster index.
ARG PIP_INDEX_URL=https://mirrors.aliyun.com/pypi/simple
RUN PIP_INDEX_URL="${PIP_INDEX_URL}" python3 -m pip install --no-cache-dir --root-user-action=ignore \
        httpx \
        matplotlib \
        numpy \
        pandas \
        Pillow \
        pydantic \
        python-dateutil \
        PyYAML \
        requests \
        rich \
        tqdm

# Must match the UID:GID that the agentcomputer host service's install.sh fixes, so bind-mounted
# workspace files stay writable by both the container and the host service.
RUN groupadd -g 2000 agentcomputer \
    && useradd -u 2000 -g agentcomputer -m -d /home/agentcomputer -s /bin/bash agentcomputer \
    && install -d -o agentcomputer -g agentcomputer -m 0750 /home/agentcomputer/workspace \
    && echo 'agentcomputer ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/agentcomputer \
    && chmod 0440 /etc/sudoers.d/agentcomputer

ENV GOPATH=/home/agentcomputer/go
ENV PATH=/usr/lib/golang/bin:/home/agentcomputer/go/bin:/home/agentcomputer/.local/bin:${PATH}
ENV PYTHONUNBUFFERED=1

# --- desktop: Chrome, Xvnc, window manager, terminal, file manager, gateway ---
# Google's yum repo with gpgcheck=1, so the Chrome RPM signature is verified.
COPY build/google-chrome.repo /etc/yum.repos.d/google-chrome.repo
COPY --from=font-shim /tmp/rpmbuild/RPMS/noarch/ /tmp/rpms/
# openssl and util-linux (mcookie) are called by desktop-entrypoint; the OS image lacks openssl.
RUN dnf install -y --setopt=install_weak_deps=False \
        /tmp/rpms/chrome-font-shim-*.noarch.rpm \
        "google-chrome-stable-${CHROME_VERSION}" \
        tigervnc-server-minimal xorg-x11-xauth xdpyinfo xprop \
        xfwm4 dbus-daemon dconf \
        at-spi2-core \
        gnome-terminal nautilus \
        python3-gobject gtk3 librsvg2 adwaita-icon-theme hicolor-icon-theme \
        google-noto-sans-cjk-ttc-fonts google-noto-color-emoji-fonts \
        dejavu-sans-fonts dejavu-sans-mono-fonts liberation-sans-fonts \
        nginx supervisor gettext-envsubst openssl util-linux \
    && dnf clean all \
    && rm -rf /var/cache/dnf /tmp/rpms

RUN curl -fsSL -o /tmp/novnc.tar.gz "https://codeload.github.com/novnc/noVNC/tar.gz/refs/tags/v${NOVNC_VERSION}" \
    && echo "${NOVNC_SHA256}  /tmp/novnc.tar.gz" | sha256sum -c - \
    && mkdir -p /usr/share/novnc \
    && tar -xzf /tmp/novnc.tar.gz -C /usr/share/novnc --strip-components=1 \
        "noVNC-${NOVNC_VERSION}/app" "noVNC-${NOVNC_VERSION}/core" "noVNC-${NOVNC_VERSION}/vendor" \
        "noVNC-${NOVNC_VERSION}/vnc.html" "noVNC-${NOVNC_VERSION}/package.json" "noVNC-${NOVNC_VERSION}/LICENSE.txt" \
    && rm -f /tmp/novnc.tar.gz \
    && PIP_INDEX_URL="${PIP_INDEX_URL}" python3 -m pip install --no-cache-dir --root-user-action=ignore "websockify==${WEBSOCKIFY_VERSION}" \
    && npm install -g --no-fund --no-audit "@playwright/mcp@${PLAYWRIGHT_MCP_VERSION}" \
    && rm -rf /root/.npm

# agent-desktop: computer use through the AT-SPI accessibility tree. The clipboard
# helper must sit beside the main binary. GitHub's release CDN drops long downloads
# from some networks, so retry with resume until the checksum matches.
RUN curl -fsSL --retry 3 -o /tmp/agent-desktop-checksums.txt \
        "${AGENT_DESKTOP_URL}/v${AGENT_DESKTOP_VERSION}/checksums.txt" \
    && expected="$(grep " agent-desktop-v${AGENT_DESKTOP_VERSION}-x86_64-unknown-linux-gnu.tar.gz\$" /tmp/agent-desktop-checksums.txt | awk '{print $1}')" \
    && for i in 1 2 3 4 5 6; do \
        if curl -fsSL --retry 3 -C - -o /tmp/agent-desktop.tar.gz \
            "${AGENT_DESKTOP_URL}/v${AGENT_DESKTOP_VERSION}/agent-desktop-v${AGENT_DESKTOP_VERSION}-x86_64-unknown-linux-gnu.tar.gz"; then \
            if [ "$(sha256sum /tmp/agent-desktop.tar.gz | awk '{print $1}')" = "${expected}" ]; then break; fi; \
            rm -f /tmp/agent-desktop.tar.gz; \
        fi; \
    done \
    && [ "$(sha256sum /tmp/agent-desktop.tar.gz | awk '{print $1}')" = "${expected}" ] \
    && tar -xzf /tmp/agent-desktop.tar.gz -C /usr/local/bin agent-desktop agent-desktop-linux-clipboard-owner \
    && chmod 0755 /usr/local/bin/agent-desktop /usr/local/bin/agent-desktop-linux-clipboard-owner \
    && rm -f /tmp/agent-desktop.tar.gz /tmp/agent-desktop-checksums.txt

COPY rootfs/ /
RUN chmod 0755 /usr/local/bin/box-chrome /usr/local/bin/desktop-dock /usr/local/bin/desktop-entrypoint \
        /usr/local/bin/desktop-healthcheck /usr/local/bin/with-display \
    && glib-compile-schemas /usr/share/glib-2.0/schemas \
    && install -d -m 1777 /tmp/.X11-unix \
    && install -d -o agentcomputer -g agentcomputer -m 0700 /run/desktop \
    && install -d -o agentcomputer -g agentcomputer -m 0755 /var/log/desktop \
    && install -d -o agentcomputer -g agentcomputer -m 0750 /home/agentcomputer/workspace/downloads

ENV DISPLAY=:1 \
    SCREEN_WIDTH=1280 \
    SCREEN_HEIGHT=800 \
    START_URL=about:blank \
    USER=agentcomputer \
    LOGNAME=agentcomputer \
    SHELL=/bin/bash \
    XAUTHORITY=/run/desktop/Xauthority \
    XDG_RUNTIME_DIR=/run/desktop/xdg \
    DBUS_SESSION_BUS_ADDRESS=unix:path=/run/desktop/xdg/bus \
    BROWSER=/usr/local/bin/box-chrome \
    GSK_RENDERER=cairo

USER agentcomputer
WORKDIR /home/agentcomputer/workspace

RUN go version \
    && node --version \
    && npm --version \
    && python3 --version \
    && ps --version \
    && python3 -c "import httpx, matplotlib, numpy, pandas, PIL, pydantic, yaml, requests, rich, tqdm" \
    && test "$(id -u):$(id -g)" = 2000:2000 \
    && sudo -n true \
    && agent-desktop version

EXPOSE 6080 9222 8931
HEALTHCHECK --interval=15s --timeout=10s --start-period=60s --retries=3 \
    CMD ["/usr/local/bin/desktop-healthcheck"]
# No CMD on purpose: the entrypoint runs its arguments instead of supervisord when given any.
ENTRYPOINT ["/usr/local/bin/desktop-entrypoint"]
