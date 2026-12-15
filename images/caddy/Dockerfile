# Caddy for the deployment: the official release (v2.11.9, go.mod) with its standard
# modules, compiled here with a patched Go toolchain and dependency fixes (go.mod pins them)
# instead of the upstream binary, which was built with Go 1.27.3 and carried 18 known
# vulnerabilities, several in the reverse proxy and HTTP/2 code this deployment uses.
# When upstream ships a release with the fixes, bump caddy in go.mod and the base tag.
FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum main.go ./
RUN go mod download && go mod verify
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags "-s -w" -o /caddy .

FROM caddy:2.11.9-alpine
# A new value (update.sh sets one each run) re-applies Alpine's package updates instead of
# reusing the layer from the first build.
ARG OS_PACKAGES_REFRESH=
RUN apk upgrade --no-cache && apk add --no-cache libcap
COPY --from=build /caddy /usr/bin/caddy
# As upstream's image does: bind 80/443 without the full root capability set.
RUN setcap cap_net_bind_service=+ep /usr/bin/caddy && /usr/bin/caddy version
