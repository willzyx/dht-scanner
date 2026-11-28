FROM alpine:3
# /run/tor is where the SOCKS socket goes. docker-compose.yml mounts a volume
# there, which takes over the directory's owner.
RUN apk add --no-cache tor \
 && install -d -o tor -m 755 /run/tor
USER tor
# Tor listens on a Unix socket and on no port at all: the socket is in a
# volume that only the scanner's container shares, so nothing else can reach
# it. The scanner runs as another user, hence WorldWritable, and has to get
# into the directory, which Tor would otherwise insist on keeping to itself,
# hence RelaxDirModeCheck.
ENTRYPOINT ["tor", "--SocksPort", "unix:/run/tor/socks WorldWritable RelaxDirModeCheck"]
