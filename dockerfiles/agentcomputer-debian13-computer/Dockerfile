# debian_13_desktop: shared shell, code and headed browser environment.
#   noVNC  :6080  HTTPS + Basic auth -> websockify unix socket -> Xvnc unix socket
#   CDP    :9222  HTTPS + Bearer      -> Chrome 127.0.0.1:9223
#   MCP    :8931  HTTP + Bearer       -> Playwright MCP 127.0.0.1:8932
# Only nginx listens on non-loopback addresses.
ARG BASE_IMAGE=debian:trixie-backports
FROM ${BASE_IMAGE}

ARG BASE_IMAGE
ARG DEBIAN_MIRROR=http://deb.debian.org/debian
ARG DEBIAN_SECURITY_MIRROR=http://deb.debian.org/debian-security
ARG PLAYWRIGHT_MCP_VERSION=0.0.83
ARG AGENT_DESKTOP_VERSION=1.3.1
# GitHub's release CDN drops long downloads from some networks; AGENT_DESKTOP_URL lets a builder
# serve the same release assets from a reachable mirror while the checksum check still applies.
ARG AGENT_DESKTOP_URL=https://github.com/vercel-labs/agent-desktop/releases/download

LABEL org.opencontainers.image.title="debian_13_desktop" \
      org.opencontainers.image.description="Shared Agent Computer computer on Debian 13 with Chrome, Playwright MCP, agent-desktop computer use and authenticated noVNC" \
      org.opencontainers.image.base.name="${BASE_IMAGE}"

RUN sed -i -E \
        -e "s#http://deb\\.debian\\.org/debian-security([[:space:]]|$)#${DEBIAN_SECURITY_MIRROR}\\1#g" \
        -e "s#http://deb\\.debian\\.org/debian([[:space:]]|$)#${DEBIAN_MIRROR}\\1#g" \
        /etc/apt/sources.list.d/debian.sources /etc/apt/sources.list.d/backports.list \
    && apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        ca-certificates curl diffutils file findutils git gnupg gzip \
        iproute2 iputils-ping jq less lsof make nodejs npm patch procps \
        python3 python3-pip python3-venv sudo tar tree unzip vim-tiny wget \
        zip util-linux openssl gettext-base \
        python3-httpx python3-matplotlib python3-numpy python3-pandas \
        python3-pil python3-pydantic python3-dateutil python3-yaml \
        python3-requests python3-rich python3-tqdm \
        tigervnc-standalone-server xauth x11-utils xfwm4 dbus-daemon \
        at-spi2-core \
        xfce4-terminal thunar python3-gi gir1.2-gtk-3.0 librsvg2-common \
        dconf-gsettings-backend gsettings-desktop-schemas libglib2.0-bin \
        adwaita-icon-theme hicolor-icon-theme fonts-noto-cjk \
        fonts-noto-color-emoji fonts-dejavu-core fonts-dejavu-mono fonts-liberation \
        nginx supervisor novnc websockify \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        -t trixie-backports golang-go \
    && rm -rf /var/lib/apt/lists/*

RUN curl -fsSL https://dl.google.com/linux/linux_signing_key.pub \
        | gpg --dearmor -o /usr/share/keyrings/google-chrome.gpg \
    && printf '%s\n' 'deb [arch=amd64 signed-by=/usr/share/keyrings/google-chrome.gpg] https://dl.google.com/linux/chrome/deb/ stable main' \
        > /etc/apt/sources.list.d/google-chrome.list \
    && apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends google-chrome-stable \
    && rm -rf /var/lib/apt/lists/* \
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

RUN groupadd -g 2000 agentcomputer \
    && useradd -u 2000 -g agentcomputer -m -d /home/agentcomputer -s /bin/bash agentcomputer \
    && install -d -o agentcomputer -g agentcomputer -m 0750 /home/agentcomputer/workspace \
    && printf '%s\n' 'agentcomputer ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/agentcomputer \
    && chmod 0440 /etc/sudoers.d/agentcomputer

COPY rootfs/ /
RUN chmod 0755 /usr/local/bin/box-chrome /usr/local/bin/desktop-dock \
        /usr/local/bin/desktop-entrypoint /usr/local/bin/desktop-healthcheck \
        /usr/local/bin/with-display \
    && glib-compile-schemas --strict /usr/share/glib-2.0/schemas \
    && install -d -m 1777 /tmp/.X11-unix \
    && install -d -o agentcomputer -g agentcomputer -m 0700 /run/desktop \
    && install -d -o agentcomputer -g agentcomputer -m 0755 /var/log/desktop \
    && install -d -o agentcomputer -g agentcomputer -m 0750 /home/agentcomputer/workspace/downloads

ENV HOME=/home/agentcomputer \
    USER=agentcomputer \
    LOGNAME=agentcomputer \
    SHELL=/bin/bash \
    LANG=C.UTF-8 \
    LC_ALL=C.UTF-8 \
    GOPATH=/home/agentcomputer/go \
    PATH=/home/agentcomputer/go/bin:/home/agentcomputer/.local/bin:${PATH} \
    PYTHONUNBUFFERED=1 \
    DISPLAY=:1 \
    SCREEN_WIDTH=1280 \
    SCREEN_HEIGHT=800 \
    START_URL=about:blank \
    XAUTHORITY=/run/desktop/Xauthority \
    XDG_RUNTIME_DIR=/run/desktop/xdg \
    DBUS_SESSION_BUS_ADDRESS=unix:path=/run/desktop/xdg/bus \
    BROWSER=/usr/local/bin/box-chrome \
    GDK_BACKEND=x11

USER agentcomputer
WORKDIR /home/agentcomputer/workspace

RUN test "$(. /etc/os-release && printf '%s' "${VERSION_ID}")" = 13 \
    && test "$(id -u):$(id -g)" = 2000:2000 \
    && sudo -n true \
    && go version && node --version && npm --version && python3 --version \
    && python3 -c "import httpx, matplotlib, numpy, pandas, PIL, pydantic, dateutil, yaml, requests, rich, tqdm, gi, websockify" \
    && google-chrome-stable --version \
    && agent-desktop version

EXPOSE 6080 9222 8931
HEALTHCHECK --interval=15s --timeout=10s --start-period=60s --retries=3 \
    CMD ["/usr/local/bin/desktop-healthcheck"]
ENTRYPOINT ["/usr/local/bin/desktop-entrypoint"]
CMD []
