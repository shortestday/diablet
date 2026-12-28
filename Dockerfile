# Stage 1: build static Diablet, scout and desktop-tab binaries in pure Go (0 external deps)
FROM golang:1.24-bookworm AS builder

WORKDIR /src
COPY go.mod bridge.go devices.go tasks.go transfer.go git.go main.go auth.go models.go responses.go oauth.go sessions.go media.go memory.go output.go resources.go storage.go turns.go scout.go tracer.go ./
COPY internal/desktop ./internal/desktop
COPY cmd/desktop-tab ./cmd/desktop-tab
COPY cmd/scout ./cmd/scout
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/diablet . \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/scout ./cmd/scout \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/desktop-tab ./cmd/desktop-tab

# Stage 2: Debian stable runtime + TigerVNC (Xvnc) + Openbox + Chromium + noVNC
FROM debian:stable-slim

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update && apt-get install -y --no-install-recommends \
    tigervnc-standalone-server \
    openbox \
    chromium \
    novnc \
    websockify \
    bash \
    curl \
    git \
    python3 \
    jq \
    ca-certificates \
    fonts-dejavu-core \
    procps \
    openssh-client \
    && rm -rf /var/lib/apt/lists/*

# Optional extra Debian packages for local toolchains (empty by default)
ARG EXTRA_APT_PACKAGES=""
RUN if [ -n "$EXTRA_APT_PACKAGES" ]; then \
    apt-get update && apt-get install -y --no-install-recommends $EXTRA_APT_PACKAGES \
    && rm -rf /var/lib/apt/lists/*; \
    fi

# Default unprivileged user for bash, Xvnc, openbox, Chromium, and websockify
# (start.sh aligns UID/GID with AGENT_UID/AGENT_GID on startup)
RUN groupadd -g 1000 agent && useradd -m -u 1000 -g 1000 -s /bin/bash agent

# Hide the noVNC floating control bar and status notices
RUN python3 -c 'p="/usr/share/novnc/vnc.html"; s=open(p).read(); css="<style>#noVNC_control_bar_anchor, #noVNC_control_bar_anchor.noVNC_vcenter, #noVNC_control_bar, #noVNC_control_bar_handle, #noVNC_hint_anchor, #noVNC_status { display: none !important; visibility: hidden !important; pointer-events: none !important; } html, body, #noVNC_container { margin: 0 !important; padding: 0 !important; background: #0d1117 !important; border-radius: 0 !important; overflow: hidden !important; }</style>\n</head>"; assert "</head>" in s; open(p,"w").write(s.replace("</head>", css, 1))'

# Minimal Openbox config: borderless maximized windows
RUN mkdir -p /etc/xdg/openbox && cat <<'EOF' >/etc/xdg/openbox/rc.xml
<?xml version="1.0" encoding="UTF-8"?>
<openbox_config xmlns="http://openbox.org/3.4/rc">
  <desktops>
    <number>1</number>
  </desktops>
  <applications>
    <application class="*">
      <decor>no</decor>
      <maximized>true</maximized>
    </application>
  </applications>
</openbox_config>
EOF

WORKDIR /app

COPY --from=builder /out/diablet /app/diablet
COPY --from=builder /out/scout /usr/local/bin/scout
COPY --from=builder /out/desktop-tab /usr/local/bin/desktop-tab
COPY index.html /app/index.html
COPY prompt.txt /app/prompt.txt
COPY prompt-b.txt /app/prompt-b.txt
COPY start.sh /app/start.sh
COPY README.md ARCHITECTURE.md BENCHMARKS.md SECURITY.md /app/docs/

RUN chmod +x /app/diablet /app/start.sh /usr/local/bin/scout /usr/local/bin/desktop-tab \
    && chown -R root:root /app/docs && chmod 755 /app/docs && chmod 644 /app/docs/*.md \
    && mkdir -p /config /projects /workspace/work /workspace/uploads /workspace/.toolbox /workspace/.diablet/chromium /workspace/.diablet/sessions/archive /workspace/.diablet/media /workspace/.diablet/scouts \
    && chown root:root /config && chmod 700 /config \
    && chown -R agent:agent /workspace /home/agent

ENV HOST=0.0.0.0 \
    PORT=8080 \
    WORKSPACE_DIR=/workspace \
    PROJECTS_DIR=/projects \
    MODELS_FILE=/config/models.json \
    AUTH_TOKEN_FILE=/config/auth.token \
    PROMPT_FILE=/app/prompt.txt \
    PROMPT_INTENSE_FILE=/app/prompt-b.txt \
    INDEX_FILE=/app/index.html \
    VNC_TARGET=http://127.0.0.1:6080 \
    PREVIEW_URL="/vnc/vnc.html?autoconnect=true&resize=remote&path=vnc/websockify" \
    AGENT_UID=1000 \
    AGENT_GID=1000 \
    DISPLAY=:99

EXPOSE 8080

ENTRYPOINT ["/app/start.sh"]
