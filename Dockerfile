# syntax=docker/dockerfile:1
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY templates ./templates
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app .

# TEST-ONLY runtime: a near-complete Debian with a full network toolkit, so the
# in-pod shell (/shell, TENANT_EXEC_ENABLED) can probe tenant isolation from
# inside a pod the way a hostile tenant that ships its own tooling would. This
# is the deliberate opposite of a minimal runtime: bigger attack surface, apt,
# a shell. Use ONLY on the test cluster. For a hardened build, go back to a
# distroless base and drop the apt layer.
FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      procps iproute2 net-tools iputils-ping traceroute \
      dnsutils netcat-openbsd curl wget nmap tcpdump socat mtr-tiny \
      jq less \
 && rm -rf /var/lib/apt/lists/*
# kubectl (only useful if a service-account token is mounted; on this platform
# it is not, so this authenticates nowhere by itself).
RUN curl -fsSLo /usr/local/bin/kubectl \
      "https://dl.k8s.io/release/$(curl -fsSL https://dl.k8s.io/release/stable.txt)/bin/linux/amd64/kubectl" \
 && chmod +x /usr/local/bin/kubectl
# Numeric non-root user, with a passwd entry so tools do not print "I have no
# name!". The platform overrides runAsUser anyway.
RUN useradd -u 65532 -m -s /bin/bash nonroot
COPY --from=build /out/app /app
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/app"]
