# Redis for the deployment (the instance's, and LiveKit's shared one with the
# voice-cluster profile): upstream's 7.4 image with Alpine's package updates applied, which
# its last rebuild was missing (busybox, OpenSSL). Redis 8 changes the licence and the data
# format; moving to it is a deliberate upgrade, not a rebuild.
FROM redis:7.4-alpine
# A new value (update.sh sets one each run) re-applies the updates instead of reusing the
# layer from the first build.
ARG OS_PACKAGES_REFRESH=
RUN apk upgrade --no-cache
