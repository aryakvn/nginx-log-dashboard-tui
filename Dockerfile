# nginx-log-analytics — single image containing collector, dashboard and loggen.
#
# Zero external Go modules: `go build` needs NO network, so this builds
# offline (as long as the two base images are present in the local cache /
# registry mirror of your offline server).
#
#   docker build -t nginx-log-analytics .
#
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd/ cmd/
COPY internal/ internal/
ENV CGO_ENABLED=0 GOFLAGS=-trimpath
RUN go build -ldflags "-s -w" -o /out/collector ./cmd/collector \
 && go build -ldflags "-s -w" -o /out/dashboard ./cmd/dashboard \
 && go build -ldflags "-s -w" -o /out/loggen ./cmd/loggen

FROM alpine:3.20
RUN adduser -D -u 10001 collector
COPY --from=build /out/collector /out/dashboard /out/loggen /usr/local/bin/
# Data dir for offsets + GeoIP database (mount volumes here)
RUN mkdir -p /data && chown collector:collector /data
USER collector
# No healthcheck (offline servers often block time-synced probes);
# compose-level depends_on + app-side retry handles ordering.
ENTRYPOINT ["/usr/local/bin/collector"]
CMD []
