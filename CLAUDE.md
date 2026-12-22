# Handover: Polytron Webstreamer

Repository: https://github.com/DHPKE/PolytronWebstreamer. How to run and develop: README.md.

## Goal

A Linux server that reads UDP multicast video from Polytron modulators (they send MPEG-2 and H.264) and outputs HLS, RTMP, WebRTC, SRT and NDI, with each format switchable. It also provides a public website with several layouts and designs, customizable in a web interface, with embedded streams and a player. Edge servers spread the bandwidth over several machines.

- 40 to 100 viewers. Number of channels, and whether viewers are local or on the internet, are still unanswered.
- The interface must be as simple and intuitive as possible, much easier than OvenMediaEngine.
- Edge servers connect with easy buttons in the web interface. Master and edge are set up automatically.
- Incoming streams have previews.

## Decisions

- **MediaMTX, not OvenMediaEngine** (approved by the owner). Viewers can open RTMP directly, channels change without a restart, MIT license. OvenMediaEngine has built-in clustering and adaptive quality; reconsider it for thousands of viewers. All engine knowledge stays in `engine.go` so it can be swapped.
- **FFmpeg in front** receives multicast, converts MPEG-2 and interlaced video, and makes previews. Browsers cannot play those formats.
- **NDI is an add-on.** The SDK is proprietary and royalty-free with its own terms. It must be downloaded from ndi.video, and FFmpeg no longer includes NDI.
- **Go with the standard library only, plain HTML/JS without a build step.** `web/hls.min.js` is hls.js 1.7.5 light.

## Plan

1. Master server and simple interface: **built, see below**
2. Automatic master and edge setup: on first start choose Master or Edge. The edge finds the master on the network or takes a typed address, shows "Connect to master", and the master shows "Accept". Edges fetch each channel once and share it. Viewers are spread over the edges, with failover. **Built, see below**
3. Website: player, several layouts and designs, visual page editor
4. One-command Linux installer, logins, monitoring, load test with 100 viewers

## How it works

- `main.go` start and stop. `store.go` settings in `data/config.json`, input checks. `api.go` web API, sign-in, proxy for HLS and WebRTC on port 8080.
- `probe.go` finds streams: joins multicast groups, then reads programs with ffprobe.
- `pipeline.go` decides per channel which FFmpeg programs run. `Manager.apply()` compares wanted and running and restarts only what changed. `proc.go` keeps programs running.
- `engine.go` writes the MediaMTX configuration and runs it. MediaMTX asks `authorize()` about every viewer; that is what makes the output switches work. Switching a format off also disconnects its viewers.
- Each channel has two engine paths: `live/<id>` with AAC sound (HLS, RTMP, SRT) and `rtc/<id>` with Opus sound (WebRTC). Video is converted once.
- H.264 that browsers can play is passed through. MPEG-2, interlaced video, and B-frames with WebRTC are converted.

### Edge servers (`edge.go`)

- `Config.Role` is `master` or `edge`, chosen with the password on the first start. Older configurations with a password or channels become `master`.
- **Finding:** the master sends a UDP broadcast every 2 seconds to port 8080 on every network port. The edge listens there and lists what it hears. A typed address works across routers.
- **Pairing:** the edge makes a random key and sends a join request (`/api/edge/join`, open to anyone, at most 10 waiting, they expire after 10 minutes). Both screens show a four-digit code made from the edge's ID and key. When a person accepts it, the master stores the edge in `Config.Edges`.
- **Sync:** every 3 seconds the edge calls `/api/edge/sync` with `Bearer <edgeID>:<key>`. It reports its viewers and gets the channels back: only ID, name, on/off and outputs, never input addresses or push destinations. It answers 202 while waiting, 403 when declined and 401 when the edge was removed. An edge that has not reported for 15 seconds counts as offline.
- **Relay:** for each channel one FFmpeg on the edge pulls `live/<id>` from the master's RTSP port 8554 as user `edge-<id>` with its key. It publishes `live/<id>` locally and, with WebRTC on, `rtc/<id>` with Opus sound. The sound is encoded to AAC again, because copying AAC from RTSP to RTSP made FFmpeg stall after about 9 seconds and MediaMTX then closed the connection. Edges never run pushes, previews or conversions.
- **Access:** `mayUse()` in `engine.go` accepts the internal password only from the machine itself (MediaMTX sends the client's `ip`). Edges may only read `live/<id>` of channels that are on, over RTSP, and only on a master. Removing an edge drops its RTSP connections by its address.
- **Spreading viewers:** `/api/watch/<id>` returns a list of servers. On the master: online edges with the fewest viewers first, then the master itself (`""`). Each viewer sent to an edge counts at once, so a crowd is spread before the next report arrives. On an edge: itself, the other edges, then the master. `player.js` tries them in order: when a server cannot be reached it moves to the next one without trying HLS there. The watch page allows `connect-src` and `media-src` to any http(s) address for that. MediaMTX allows other origins by default.
- **HLS address balancing:** a request for `/live/<id>/index.m3u8` on the master without a query is redirected to the least busy edge, for VLC, TVs and other players that get a link. The player page adds `?direct` so its own choice stays.
- Output switches still work on edges: the edge checks its copy of the channels, and `apply()` drops viewers whose format was switched off.

## Tested with simulated channels in a cloud container

- `docker compose --profile test up --build` with five test channels: MPEG-2 SD interlaced, H.264 1080 interlaced, H.264 720p and one stream with two MPEG-2 programs.
- Search, previews, adding channels, renaming, addresses, output switches and error messages in Chrome.
- Playback in Chrome over WebRTC and HLS. RTMP and SRT were read with ffprobe, RTMP push was sent to a second MediaMTX. SD keeps its 16:9 shape.
- A format that is off refuses viewers, and switching it off disconnects them. Strangers cannot publish.
- After a signal loss a channel shows "No signal" and was live again about 13 seconds after the signal returned.
- `go test ./...` covers address ranges, access rules and the conversion decision.

## Edges tested in WSL (Debian 13, MediaMTX 1.23.0, FFmpeg 7.1)

- Master in the normal network and edge in a network namespace (`ip netns`), joined by a virtual cable. This gives each its own ports without Docker.
- The edge found the master by broadcast. Connect, the code on both sides and Accept in the real interface in Chromium. Strangers cannot accept. Decline was not tried.
- Both channels ran on the edge without interruption. HLS from the edge with the master's page as the origin; CORS headers are correct.
- Chromium played the watch page served by the master over WebRTC from the edge. After the edge was killed, the player continued from the master after about 6 to 8 seconds.
- Viewers on the edge are counted on the master. The plain HLS address on the master redirects to the edge, and FFmpeg played it.
- Switching HLS off on the master made the edge refuse HLS within seconds.
- RTSP on the master refuses strangers, unknown edges and the internal password from the network.
- Removing an edge ends its connections at once. Disconnecting on the edge removes it on the master. A restarted edge reconnects by itself. An edge that is not connected can become a master.
- `go test ./...` also covers the access rules for edges, the order of servers and how a crowd of viewers is spread.
- By the way: WSL on a laptop with an NVIDIA chip found the `nvidia` encoder, and the MPEG-2 SD test channel was converted with `h264_nvenc` and went live with a correct preview. Its playback was not checked.

## Not tested or not finished

- Never run against a real Polytron or a real network with several ports.
- Hardware conversion (Intel, NVIDIA, VA-API) is written, but there was no graphics chip to test it. The container has no NVIDIA support. Without a chip it uses the processor.
- NDI switch is visible but disabled. Nothing behind it exists.
- WebRTC for viewers on the internet needs the public address in the MediaMTX setting `webrtcAdditionalHosts`; there is no setting for it yet.
- The interface has no HTTPS. Put it behind a reverse proxy before opening it to the internet.
- Everyone who knows a channel's address can watch it. There are no viewer logins.
- Edges: only one edge and one machine with namespaces, never real machines or several edges at once. The edge's key and the sync travel unencrypted over the network. Anyone who reads them on the network can fetch the channels and see the channel list, but cannot change anything.
- Edges: a page on HTTPS cannot use edges on plain HTTP (browsers block mixed content). Each edge then needs its own HTTPS address, entered as its address for viewers.
- Edges: every edge fetches every channel that is on, even when nobody watches there.
- Edges: if the master fails, viewers who are already watching on an edge keep watching while the edge still has the stream. New viewers need the edge's own address, because the player page and the server list come from the master.
- RTMP and SRT are not spread; each device stays on the server whose address it has.
- No load test. HLS in Safari and SRT push are untested.
- With four processor cores shared with the simulator and Chrome, 1080p WebRTC reached only 12 pictures per second.

## Next steps

1. Try it with one real Polytron channel and compare the picture, sound and format shown.
2. Test hardware conversion on the real server.
3. Test edges with real machines: two or three edges, viewers on the internet, and an edge behind a router.
4. Start step 3 (website).
