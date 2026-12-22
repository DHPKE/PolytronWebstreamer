# Polytron Webstreamer

Receives TV channels from a Polytron headend over UDP multicast and offers them as HLS, WebRTC, RTMP and SRT. Everything is set up in a web interface.

## Run it

You need a Linux machine with Docker that is on the same network as the Polytron.

```sh
docker compose up -d --build
```

Open `http://<address of the machine>:8080`, choose **Master** and a password, press **Add channels** and enter an address such as `239.1.1.1:1234` or a range such as `239.1.1.1-20:1234`.

If the machine has several network ports, choose the one connected to the Polytron under **Settings**.

### Edge servers

Edges take viewers off the master. Install the server the same way on another machine and choose **Edge** on the first start. The edge lists the masters it finds on the local network; press **Connect to master**, or type the master's address. The master then shows a request with a four-digit code: press **Accept** if the edge shows the same code.

From then on the edge fetches each channel once from the master and serves viewers itself. The player page `/watch/<channel>` and the HLS address on the master send each new viewer to the least busy edge, and the player moves to another server when one fails. RTMP and SRT devices stay on the server they connect to, so give them an edge's address.

Under **Edges** on the master you can change the address viewers use to reach an edge, for example when it has a public name, or remove it.

Edges and master talk over HTTPS and RTSPS with their own certificates, so the connection is encrypted even across the internet. Do the pairing (Connect and Accept) on a trusted network: the four-digit code catches a mix-up, but not someone who intercepts the connection at that moment. Open the ports below on the master for edges that are not on the local network, and connect them with the typed address.

### Viewers on the internet

- Enter the server's public name or IP address under **Settings → Public address**. WebRTC needs it when the server is behind a router. For an edge, its address for viewers is used.
- The server also answers over HTTPS on port 8443. Under **Settings → HTTPS certificate** upload a certificate for the server's name, for example `fullchain.pem` and `privkey.pem` from Let's Encrypt, and replace it before it expires. Without one, browsers warn.
- A page on HTTPS can only use edges that also have HTTPS: give each such edge a certificate (the same button on the edge's page) and an `https://` address for viewers on the master.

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
| 8080 UDP | Edges find the master on the local network |
| 8443 TCP | The same over HTTPS; edges talk to the master here |
| 8322 TCP | Edges fetch the channels from the master (RTSPS, only with the edge's key) |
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
