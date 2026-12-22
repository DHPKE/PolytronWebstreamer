# Polytron Webstreamer

Receives TV channels from a Polytron headend over UDP multicast and offers them as HLS, WebRTC, RTMP and SRT. Everything is set up in a web interface.

## Run it

You need a Linux machine with Docker that is on the same network as the Polytron.

```sh
docker compose up -d --build
```

Open `http://<address of the machine>:8080`, choose a password, press **Add channels** and enter an address such as `239.1.1.1:1234` or a range such as `239.1.1.1-20:1234`.

If the machine has several network ports, choose the one connected to the Polytron under **Settings**.

### Without a Polytron

```sh
docker compose --profile test up --build
```

This also sends five test channels. Find them with `239.255.10.1-4:1234`.

### On Windows

Use Docker inside WSL 2 for development with the test channels. Real multicast from the network usually does not reach WSL or Docker Desktop, so use a Linux machine for the Polytron itself.

## Ports

| Port | Use |
| --- | --- |
| 8080 TCP | Web interface, player, HLS and the start of WebRTC |
| 8189 UDP and TCP | WebRTC video |
| 1935 TCP | RTMP |
| 8890 UDP | SRT |

## Develop

Go 1.24 or newer, no other Go packages. `ffmpeg`, `ffprobe` and `mediamtx` 1.23.0 must be installed.

```sh
go test ./...
go run . -mediamtx /path/to/mediamtx
sh tools/fake-polytron.sh      # test channels in a second terminal
```

Set `DEBUG=1` to log the complete output of a program that stopped.
