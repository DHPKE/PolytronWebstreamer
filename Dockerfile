FROM golang:1.24-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /streamserver .

# Official MediaMTX image that already contains FFmpeg.
FROM bluenviron/mediamtx:1.23.0-ffmpeg
# The driver for Intel graphics chips, see docker-compose.gpu.yml. It exists only for x86.
RUN if [ "$(apk --print-arch)" = x86_64 ]; then apk add --no-cache intel-media-driver; fi
COPY --from=build /streamserver /streamserver
COPY tools/fake-polytron.sh /fake-polytron.sh
VOLUME /data
ENTRYPOINT ["/streamserver", "-mediamtx", "/mediamtx", "-data", "/data"]
