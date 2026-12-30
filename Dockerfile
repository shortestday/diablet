# Stage 1: build static Diablet, scout and desktop CLI binaries in pure Go (0 external deps)
FROM golang:1.24-bookworm AS builder

WORKDIR /src
COPY go.mod audio.go bridge.go devices.go tasks.go transfer.go git.go main.go auth.go models.go responses.go oauth.go sessions.go media.go memory.go output.go resources.go storage.go turns.go scout.go tracer.go ./
COPY icons ./icons
COPY internal/desktop ./internal/desktop
COPY cmd/desktop-tab ./cmd/desktop-tab
COPY cmd/desktop-term ./cmd/desktop-term
COPY cmd/scout ./cmd/scout
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/diablet . \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/scout ./cmd/scout \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/desktop-tab ./cmd/desktop-tab \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/desktop-term ./cmd/desktop-term

# Stage 2: Debian stable runtime + headless Chromium
FROM debian:stable-slim

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update && apt-get install -y --no-install-recommends \
    chromium \
    bash \
    curl \
    git \
    python3 \
    python-is-python3 \
    file \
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

# Default unprivileged user for bash and headless Chromium
# (start.sh aligns UID/GID with AGENT_UID/AGENT_GID on startup)
RUN groupadd -g 1000 agent && useradd -m -u 1000 -g 1000 -s /bin/bash agent

WORKDIR /app

COPY --from=builder /out/diablet /app/diablet
COPY --from=builder /out/scout /usr/local/bin/scout
COPY --from=builder /out/desktop-tab /usr/local/bin/desktop-tab
COPY --from=builder /out/desktop-term /usr/local/bin/desktop-term
COPY index.html /app/index.html
COPY prompt.txt /app/prompt.txt
COPY prompt-b.txt /app/prompt-b.txt
COPY start.sh /app/start.sh
COPY README.md ARCHITECTURE.md BENCHMARKS.md SECURITY.md /app/docs/

RUN chmod +x /app/diablet /app/start.sh /usr/local/bin/scout /usr/local/bin/desktop-tab /usr/local/bin/desktop-term \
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
    AGENT_UID=1000 \
    AGENT_GID=1000

EXPOSE 8080

ENTRYPOINT ["/app/start.sh"]
