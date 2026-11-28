FROM alpine:3
RUN apk add --no-cache tor
USER tor
EXPOSE 9050
# Listen on all interfaces of the container; docker-compose.yml publishes the
# port on the host's loopback only.
ENTRYPOINT ["tor", "--SocksPort", "0.0.0.0:9050"]
