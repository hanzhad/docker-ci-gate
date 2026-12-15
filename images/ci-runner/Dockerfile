# Unified v2 Kata micro-VM runner image (tini PID 1 + ci-pod-init + inner dockerd).
FROM --platform=$BUILDPLATFORM golang:1.25 AS podinit-builder

ARG TARGETARCH

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ci-pod-init ./cmd/ci-pod-init
COPY internal/podinit ./internal/podinit
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/ci-pod-init ./cmd/ci-pod-init

FROM ubuntu:24.04

ARG RUNNER_UID=1001
ARG RUNNER_GID=1001
ARG TARGETARCH

ENV DEBIAN_FRONTEND=noninteractive

# Base utilities, tini PID 1, dnsmasq NXDOMAIN resolver, loop/ext4/iptables tools,
# runner .NET runtime dependencies, and Playwright browser shared libraries.
RUN apt-get update && apt-get install -y --no-install-recommends \
      tini \
      dnsmasq-base \
      e2fsprogs \
      util-linux \
      kmod \
      iptables \
      iproute2 \
      perl \
      lsof \
      zstd \
      git \
      openssh-client \
      curl \
      jq \
      ca-certificates \
      gnupg \
      lsb-release \
      software-properties-common \
      sudo \
      zip \
      unzip \
      python3 \
      libicu74 \
      libkrb5-3 \
      liblttng-ust1t64 \
      libnss3 \
      libnspr4 \
      libatk1.0-0t64 \
      libatk-bridge2.0-0t64 \
      libcups2t64 \
      libdrm2 \
      libdbus-1-3 \
      libxkbcommon0 \
      libatspi2.0-0t64 \
      libxcomposite1 \
      libxdamage1 \
      libxfixes3 \
      libxrandr2 \
      libgbm1 \
      libasound2t64 \
      libpango-1.0-0 \
      libcairo2 \
      libgtk-3-0t64 \
      libgdk-pixbuf-2.0-0 \
      libgstreamer1.0-0 \
      libgstreamer-plugins-base1.0-0 \
      libgstreamer-plugins-bad1.0-0 \
      libxslt1.1 \
      libwoff1 \
      libharfbuzz-icu0 \
      libenchant-2-2 \
      libsecret-1-0 \
      libhyphen0 \
      libmanette-0.2-0 \
      libflite1 \
      libgles2 \
      fonts-liberation \
      fonts-noto-color-emoji \
    && rm -rf /var/lib/apt/lists/*

# Official Docker CE (dockerd, buildx, compose) for isolated inner micro-VM Docker.
RUN install -m 0755 -d /etc/apt/keyrings \
    && curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc \
    && chmod a+r /etc/apt/keyrings/docker.asc \
    && printf 'deb [arch=%s signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable\n' \
         "$(dpkg --print-architecture)" > /etc/apt/sources.list.d/docker.list \
    && apt-get update && apt-get install -y --no-install-recommends \
         docker-ce \
         docker-ce-cli \
         containerd.io \
         docker-buildx-plugin \
         docker-compose-plugin \
    && rm -rf /var/lib/apt/lists/*

# PHP 8.4 (with CLI apcu disabled) + PostgreSQL 19 client + PostgreSQL 16 server (cluster dropped).
RUN add-apt-repository -y ppa:ondrej/php \
    && curl -fsSL https://www.postgresql.org/media/keys/ACCC4CF8.asc -o /etc/apt/keyrings/pgdg.asc \
    && chmod a+r /etc/apt/keyrings/pgdg.asc \
    && printf 'deb [arch=%s signed-by=/etc/apt/keyrings/pgdg.asc] https://apt.postgresql.org/pub/repos/apt noble-pgdg main\n' \
         "$(dpkg --print-architecture)" > /etc/apt/sources.list.d/pgdg.list \
    && apt-get update && apt-get install -y --no-install-recommends \
         php8.4-cli \
         php8.4-pgsql \
         php8.4-bcmath \
         php8.4-mbstring \
         php8.4-intl \
         php8.4-xml \
         php8.4-gd \
         php8.4-zip \
         php8.4-curl \
         php8.4-apcu \
         postgresql-client-19 \
         postgresql-16 \
    && phpdismod -v 8.4 -s cli apcu \
    && pg_dropcluster --stop 16 main || true \
    && rm -rf /var/lib/apt/lists/*

# Fixed runner UID/GID 1001 with passwordless sudo and docker group membership.
RUN groupadd -g "${RUNNER_GID}" runner \
    && useradd -m -u "${RUNNER_UID}" -g "${RUNNER_GID}" -G docker -s /bin/bash runner \
    && printf 'runner ALL=(ALL) NOPASSWD:ALL\n' > /etc/sudoers.d/runner \
    && chmod 0440 /etc/sudoers.d/runner \
    && printf '[safe]\n\tdirectory = *\n' > /etc/gitconfig \
    && chmod 0644 /etc/gitconfig

# GitHub Actions Runner installed under /home/runner/actions-runner and multi-arch gh CLI.
ARG RUNNER_VERSION=2.339.0
ARG GH_VERSION=2.97.0
RUN arch="${TARGETARCH:-amd64}"; \
    case "$arch" in \
      amd64) runner_arch=x64; gh_arch=amd64 ;; \
      arm64) runner_arch=arm64; gh_arch=arm64 ;; \
      *) echo "unsupported arch: $arch" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_${gh_arch}.tar.gz" \
      | tar -xz -C /usr/local --strip-components=1 "gh_${GH_VERSION}_linux_${gh_arch}/bin/gh"; \
    mkdir -p /home/runner/actions-runner /opt/hostedtoolcache /opt/ms-playwright /mnt/seed /mnt/ephemeral /mnt/pod-scratch; \
    curl -fsSL "https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/actions-runner-linux-${runner_arch}-${RUNNER_VERSION}.tar.gz" \
      -o /tmp/runner.tar.gz; \
    tar -xzf /tmp/runner.tar.gz -C /home/runner/actions-runner; \
    rm -f /tmp/runner.tar.gz; \
    chown -R runner:runner /home/runner /opt/hostedtoolcache /opt/ms-playwright; \
    chown runner:runner /usr/local/bin

ENV RUNNER_MANUALLY_TRAP_SIG=1 \
    AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache \
    PLAYWRIGHT_BROWSERS_PATH=/opt/ms-playwright \
    ImageOS=ubuntu24

COPY --from=podinit-builder /out/ci-pod-init /usr/local/bin/ci-pod-init
COPY images/ci-runner/seed.sh /usr/local/bin/seed-v2.sh
RUN chmod 0755 /usr/local/bin/ci-pod-init /usr/local/bin/seed-v2.sh

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/ci-pod-init"]
