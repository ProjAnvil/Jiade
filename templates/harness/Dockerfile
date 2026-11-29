FROM golang:1.26-alpine AS build

WORKDIR /src
# Dependencies are vendored so the image builds without network access.
COPY . .
RUN CGO_ENABLED=0 GOWORK=off GOFLAGS=-mod=vendor go build -trimpath -o /out/harnessd ./cmd/harnessd

FROM alpine:3.21
# Each container runs under a distinct UID. The Workload API attests that UID
# with SO_PEERCRED, so shared directories must be writable by every workload.
RUN mkdir -p /data /run/identity /app/web /workspace && chmod 0777 /data /run/identity /app/web /workspace
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/harnessd /usr/local/bin/harnessd
COPY web /app/web
USER 10001
EXPOSE 8080 3128
