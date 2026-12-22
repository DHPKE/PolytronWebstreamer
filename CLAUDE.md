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
2. Automatic master and edge setup: on first start choose Master or Edge. The edge finds the master on the network or takes a typed address, shows "Connect to master", and the master shows "Accept". Edges fetch each channel once and share it. Viewers are spread over the edges, with failover.
3. Website: player, several layouts and designs, visual page editor
4. One-command Linux installer, logins, monitoring, load test with 100 viewers

## How it works

- `main.go` start and stop. `store.go` settings in `data/config.json`, input checks. `api.go` web API, sign-in, proxy for HLS and WebRTC on port 8080.
- `probe.go` finds streams: joins multicast groups, then reads programs with ffprobe.
- `pipeline.go` decides per channel which FFmpeg programs run. `Manager.apply()` compares wanted and running and restarts only what changed. `proc.go` keeps programs running.
- `engine.go` writes the MediaMTX configuration and runs it. MediaMTX asks `authorize()` about every viewer; that is what makes the output switches work. Switching a format off also disconnects its viewers.
- Each channel has two engine paths: `live/<id>` with AAC sound (HLS, RTMP, SRT) and `rtc/<id>` with Opus sound (WebRTC). Video is converted once.
- H.264 that browsers can play is passed through. MPEG-2, interlaced video, and B-frames with WebRTC are converted.

## Tested with simulated channels in a cloud container

- `docker compose --profile test up --build` with five test channels: MPEG-2 SD interlaced, H.264 1080 interlaced, H.264 720p and one stream with two MPEG-2 programs.
- Search, previews, adding channels, renaming, addresses, output switches and error messages in Chrome.
- Playback in Chrome over WebRTC and HLS. RTMP and SRT were read with ffprobe, RTMP push was sent to a second MediaMTX. SD keeps its 16:9 shape.
- A format that is off refuses viewers, and switching it off disconnects them. Strangers cannot publish.
- After a signal loss a channel shows "No signal" and was live again about 13 seconds after the signal returned.
- `go test ./...` covers address ranges, access rules and the conversion decision.

## Not tested or not finished

- Never run against a real Polytron or a real network with several ports.
- Hardware conversion (Intel, NVIDIA, VA-API) is written, but there was no graphics chip to test it. The container has no NVIDIA support. Without a chip it uses the processor.
- NDI switch is visible but disabled. Nothing behind it exists.
- WebRTC for viewers on the internet needs the public address in the MediaMTX setting `webrtcAdditionalHosts`; there is no setting for it yet.
- The interface has no HTTPS. Put it behind a reverse proxy before opening it to the internet.
- Everyone who knows a channel's address can watch it. There are no viewer logins.
- No load test. HLS in Safari and SRT push are untested.
- With four processor cores shared with the simulator and Chrome, 1080p WebRTC reached only 12 pictures per second.

## Next steps

1. Try it with one real Polytron channel and compare the picture, sound and format shown.
2. Test hardware conversion on the real server.
3. Start step 2 (edge servers).
