FROM golang:1.26 AS build
WORKDIR /src
# The module has no external dependencies, so there is nothing to pre-download.
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /crawler .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /crawler /crawler
EXPOSE 6881/udp
ENTRYPOINT ["/crawler"]
