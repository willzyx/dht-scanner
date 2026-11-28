FROM golang:1.26 AS build

# protoc turns store/torrent.proto into Go code. The plugin it calls is pinned
# by the tool directive in go.mod and built by `go generate`.
RUN apt-get update \
 && apt-get install -y --no-install-recommends protobuf-compiler \
 && rm -rf /var/lib/apt/lists/*

WORKDIR /src
# Resolved before the sources are copied, so a source-only change reuses the cache.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN go generate ./store \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /dht-scanner . \
 && mkdir /data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /dht-scanner /dht-scanner
# The scanner needs no privileges of its own. /data is created owned by its
# user: a new empty Docker volume mounted there takes over that ownership.
COPY --from=build --chown=nonroot:nonroot /data /data
EXPOSE 6881/udp 8468/tcp
ENTRYPOINT ["/dht-scanner"]
