# syntax=docker/dockerfile:1
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY templates ./templates
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app .

# Static busybox, so the in-pod shell (TENANT_EXEC_ENABLED) has tools like
# nc/wget/nslookup even on distroless. A real tenant ships its own tooling the
# same way. Harmless when exec stays disabled (the default).
FROM busybox:1.36-musl AS busybox

# Distroless static, numeric non-root user (PSA "restricted" in tenant namespaces).
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
COPY --from=busybox /bin/busybox /bin/busybox
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/app"]
