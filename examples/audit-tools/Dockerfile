# The reference tools image for ../app-audit.yml: every command the audit's prompts tell an agent to reach for, baked in, because a probe step runs with network: none and can install nothing.

FROM python:3.12-slim-bookworm

# Nothing below may stop to ask a question: a build has no terminal.
ENV DEBIAN_FRONTEND=noninteractive

# Distribution packages take the distribution's own signing as their check; nmap, the DNS and socket tools answer only on loopback under network: none.
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates curl git jq ripgrep sqlite3 xxd unzip xz-utils \
      nmap dnsutils iputils-ping netcat-openbsd \
 && rm -rf /var/lib/apt/lists/*

# Pinned by version AND by sha256, each sum the publisher's own for that release: a tag can be moved, a digest cannot.
ARG NUCLEI_VERSION=3.11.1
ARG NUCLEI_SHA256_AMD64=ea63d4ae232808cd7c6bc00d0142428e231fab59dae01042246097d195835ab6
ARG NUCLEI_SHA256_ARM64=8044e3d9768ba0a744b2872c1a87e813006f013da97ca9f50f7661a4203bec07
ARG HTTPX_VERSION=1.12.0
ARG HTTPX_SHA256_AMD64=9d8439e8b6c9aa7d1e2314817a392e00d5178da3af5652f7475f88868f418f76
ARG HTTPX_SHA256_ARM64=fd7b123c1dfbc3d69f19f524e4eebcd6ec06b9a6cbd56813c76f11645197331e
ARG FFUF_VERSION=2.3.0
ARG FFUF_SHA256_AMD64=b2a3c725fcb9da175159682f54d6e9149f2905b00d84d155e7efc5d599975ceb
ARG FFUF_SHA256_ARM64=e2d712615d53da797ee929006e41f2df5a7960a5353133db9c150ddaa22ae4e8
ARG DALFOX_VERSION=3.2.4
ARG DALFOX_SHA256_AMD64=c11cfd2f8261973f0a2a2a1eba5a147ce77712a29acfa6343f9847fb8bb7eca2
ARG DALFOX_SHA256_ARM64=fd56b0b7da2d06868cd73b504f41d21314629feffcd5bdc97718db1c9dd2fa70

# One fetch-and-verify for all four, so no tool can be added without its sum: a download whose digest differs stops the build before anything is unpacked.
RUN set -eu; \
    arch="$(dpkg --print-architecture)"; \
    case "$arch" in \
      amd64) dalfox_arch=x86_64;  nuclei_sum="$NUCLEI_SHA256_AMD64"; httpx_sum="$HTTPX_SHA256_AMD64"; ffuf_sum="$FFUF_SHA256_AMD64"; dalfox_sum="$DALFOX_SHA256_AMD64" ;; \
      arm64) dalfox_arch=aarch64; nuclei_sum="$NUCLEI_SHA256_ARM64"; httpx_sum="$HTTPX_SHA256_ARM64"; ffuf_sum="$FFUF_SHA256_ARM64"; dalfox_sum="$DALFOX_SHA256_ARM64" ;; \
      *) echo "no pinned downloads for architecture $arch" >&2; exit 1 ;; \
    esac; \
    fetch() { curl -fsSL "$1" -o "$2"; echo "$3  $2" | sha256sum -c -; }; \
    work="$(mktemp -d)"; cd "$work"; \
    fetch "https://github.com/projectdiscovery/nuclei/releases/download/v${NUCLEI_VERSION}/nuclei_${NUCLEI_VERSION}_linux_${arch}.zip" nuclei.zip "$nuclei_sum"; \
    unzip -q nuclei.zip nuclei -d /usr/local/bin; \
    fetch "https://github.com/projectdiscovery/httpx/releases/download/v${HTTPX_VERSION}/httpx_${HTTPX_VERSION}_linux_${arch}.zip" httpx.zip "$httpx_sum"; \
    unzip -q httpx.zip httpx -d /usr/local/bin; \
    fetch "https://github.com/ffuf/ffuf/releases/download/v${FFUF_VERSION}/ffuf_${FFUF_VERSION}_linux_${arch}.tar.gz" ffuf.tgz "$ffuf_sum"; \
    tar -xzf ffuf.tgz -C /usr/local/bin ffuf; \
    fetch "https://github.com/hahwul/dalfox/releases/download/v${DALFOX_VERSION}/dalfox-v${DALFOX_VERSION}-linux-${dalfox_arch}-musl.tar.gz" dalfox.tgz "$dalfox_sum"; \
    tar -xzf dalfox.tgz --strip-components=1 -C /usr/local/bin "dalfox-v${DALFOX_VERSION}-linux-${dalfox_arch}-musl/dalfox"; \
    cd /; rm -rf "$work"; \
    chmod 0755 /usr/local/bin/nuclei /usr/local/bin/httpx /usr/local/bin/ffuf /usr/local/bin/dalfox; \
    nuclei -version; httpx -version; ffuf -V; dalfox --version

# sqlmap and the nuclei templates publish no archive with a sum, so each is fetched as the one commit its tag named when this was written: a commit id is a digest of the tree.
ARG SQLMAP_COMMIT=cceda39208b5aad478de2c3f731df4239d9881f6
ARG NUCLEI_TEMPLATES_COMMIT=79fb682760ab3d5b0e22afbb44709353cbebf023

RUN set -eu; \
    at_commit() { \
      mkdir -p "$2"; cd "$2"; git init -q; \
      git fetch -q --depth 1 "$1" "$3"; \
      test "$(git rev-parse FETCH_HEAD)" = "$3"; \
      git -c advice.detachedHead=false checkout -q FETCH_HEAD; \
      rm -rf .git; cd /; \
    }; \
    at_commit https://github.com/sqlmapproject/sqlmap /opt/sqlmap "$SQLMAP_COMMIT"; \
    ln -s /opt/sqlmap/sqlmap.py /usr/local/bin/sqlmap; \
    sqlmap --version; \
    at_commit https://github.com/projectdiscovery/nuclei-templates /opt/nuclei-templates "$NUCLEI_TEMPLATES_COMMIT"; \
    count="$(find /opt/nuclei-templates -name '*.yaml' | wc -l)"; \
    echo "nuclei templates baked: $count"; \
    test "$count" -gt 5000

# Baked at a fixed path and its updater switched off: nuclei otherwise downloads its templates on first run, which network: none refuses, and into a HOME that differs by user.
ENV NUCLEI_TEMPLATES_DIR=/opt/nuclei-templates \
    DISABLE_NUCLEI_TEMPLATES_PUBLIC_DOWNLOAD=true

# Node is here for Playwright and for targets built with it; the sum is from nodejs.org's SHASUMS256.txt for this release.
ARG NODE_VERSION=22.23.4
ARG NODE_SHA256_AMD64=1805bcd35e6815559bd2eb97db438d3fdb0eb3a5e6a977b7c1badca76337e9ce
ARG NODE_SHA256_ARM64=6287aa46b6c375d816e63ae66d024fbbfd70404825aabdfdf898a970871d2f4b

RUN set -eu; \
    arch="$(dpkg --print-architecture)"; \
    case "$arch" in \
      amd64) node_arch=x64;   sum="$NODE_SHA256_AMD64" ;; \
      arm64) node_arch=arm64; sum="$NODE_SHA256_ARM64" ;; \
      *) echo "no pinned node for architecture $arch" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://nodejs.org/dist/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-${node_arch}.tar.xz" -o /tmp/node.txz; \
    echo "$sum  /tmp/node.txz" | sha256sum -c -; \
    tar -xJf /tmp/node.txz -C /usr/local --strip-components=1 --no-same-owner; \
    rm -f /tmp/node.txz; \
    node --version

# One browsers directory for every user: a probe may run as root or as the target's own user, and Playwright otherwise looks under whichever HOME it finds.
ENV PLAYWRIGHT_BROWSERS_PATH=/opt/playwright-browsers

# The npm package is pinned by version and carries npm's own integrity check; the Chromium it downloads is the build that version names, fetched over TLS with no sum of ours.
ARG PLAYWRIGHT_VERSION=1.65.1

RUN set -eu; \
    npm install -g --no-fund --no-audit "playwright@${PLAYWRIGHT_VERSION}"; \
    playwright install --with-deps chromium; \
    chmod -R a+rX "$PLAYWRIGHT_BROWSERS_PATH"; \
    rm -rf /var/lib/apt/lists/* /root/.npm

# Scripts resolve the globally installed package without a node_modules beside them.
ENV NODE_PATH=/usr/local/lib/node_modules

# A Go target is built and its tests run inside this image, offline once the build step has fetched its modules; the sum is go.dev's for this release.
ARG GO_VERSION=1.27.4
ARG GO_SHA256_AMD64=7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840
ARG GO_SHA256_ARM64=3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92

RUN set -eu; \
    arch="$(dpkg --print-architecture)"; \
    case "$arch" in \
      amd64) sum="$GO_SHA256_AMD64" ;; \
      arm64) sum="$GO_SHA256_ARM64" ;; \
      *) echo "no pinned go for architecture $arch" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${arch}.tar.gz" -o /tmp/go.tgz; \
    echo "$sum  /tmp/go.tgz" | sha256sum -c -; \
    tar -xzf /tmp/go.tgz -C /usr/local --no-same-owner; \
    rm -f /tmp/go.tgz; \
    /usr/local/go/bin/go version

ENV PATH=/usr/local/go/bin:$PATH

# Last, so it covers everything installed above: an agent running as an unprivileged user must find no setuid or setgid file to become root through.
RUN find / -xdev -type f -perm /6000 -exec chmod a-s {} + \
 && test -z "$(find / -xdev -type f -perm /6000 2>/dev/null)"

# None, so `docker run` of this image runs the command it is given; steps runs past an entrypoint anyway.
ENTRYPOINT []
