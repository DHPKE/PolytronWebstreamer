FROM golang:1.24-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /streamserver .

# Official MediaMTX image that already contains FFmpeg.
FROM bluenviron/mediamtx:1.23.0-ffmpeg
COPY --from=build /streamserver /streamserver
COPY tools/fake-polytron.sh /fake-polytron.sh
VOLUME /data
ENTRYPOINT ["/streamserver", "-mediamtx", "/mediamtx", "-data", "/data"]
