FROM alpine:3.23
RUN apk add --no-cache ca-certificates vnstat
ARG TARGETOS
ARG TARGETARCH
COPY ${TARGETOS}/${TARGETARCH}/fsb /app/fsb
ENTRYPOINT ["/app/fsb", "run"]
