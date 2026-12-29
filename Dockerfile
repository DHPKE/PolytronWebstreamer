FROM golang:1.24-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /streamserver .

# The helpers for TR-10 (JPEG XS and more) and OMT, on the same Alpine as the last image.
FROM bluenviron/mediamtx:1.23.0-ffmpeg AS helpers
RUN apk add --no-cache git make cmake nasm gcc g++ musl-dev linux-headers coreutils openssl-dev
COPY tools /tools
RUN sh /tools/helpers.sh /out

# Official MediaMTX image that already contains FFmpeg.
FROM bluenviron/mediamtx:1.23.0-ffmpeg
# The driver for Intel graphics chips, see docker-compose.gpu.yml. It exists only for x86.
RUN if [ "$(apk --print-arch)" = x86_64 ]; then apk add --no-cache intel-media-driver; fi
RUN apk add --no-cache libstdc++
COPY --from=build /streamserver /streamserver
COPY --from=helpers /out/ /usr/local/bin/
COPY tools/fake-polytron.sh /fake-polytron.sh
VOLUME /data
ENTRYPOINT ["/streamserver", "-mediamtx", "/mediamtx", "-data", "/data"]
