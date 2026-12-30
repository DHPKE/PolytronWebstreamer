# Handover: Polytron Webstreamer

Repository: https://github.com/DHPKE/PolytronWebstreamer. How to run and develop: README.md.

## Goal

A Linux server that reads UDP multicast video from Polytron modulators (they send MPEG-2 and H.264) and outputs HLS, RTMP, WebRTC and SRT, with each format switchable, plus multicast with SAP, optional AES67 sound, NDI, OMT and TR-10 with NMOS on the local network. It also provides a public website with several layouts and designs, customizable in a web interface, with embedded streams and a player. Edge servers spread the bandwidth over several machines.

- 40 to 100 viewers. Number of channels, and whether viewers are local or on the internet, are still unanswered.
- The interface must be as simple and intuitive as possible, much easier than OvenMediaEngine.
- Edge servers connect with easy buttons in the web interface. Master and edge are set up automatically.
- Incoming streams have previews.

## Decisions

- **MediaMTX, not OvenMediaEngine** (approved by the owner). Viewers can open RTMP directly, channels change without a restart, MIT license. OvenMediaEngine has built-in clustering and adaptive quality; reconsider it for thousands of viewers. All engine knowledge stays in `engine.go` so it can be swapped.
- **FFmpeg in front** receives multicast, converts MPEG-2 and interlaced video, and makes previews. Browsers cannot play those formats.
- **Any input to any output** (owner, December 2026: "this application should take all formats and should playout to all formats, i.e. NDI > HLS, UDP > WebRTC"). Every input becomes `live/<id>`, every output reads `live/<id>`, so adding an input or output type makes all combinations work; tests cover each input once and each output once, plus the owner's two examples end to end.
- **NDI as an optional helper** (owner, December 2026: "build both", after first choosing web only). The NDI SDK is proprietary, royalty-free, and must be downloaded by whoever builds it; FFmpeg no longer includes NDI. So NDI lives in a small C helper (`tools/ndi-bridge`) that loads `libndi.so.6` at run time: the Go server, the repository and the Docker image contain nothing from NDI, and without the helper or the runtime the switch is greyed out with the reason. Dicaffeine (dicaffeine.com) was checked as a ready-made bridge and does not fit: closed GUI, no input from SRT, RTSP, HLS or UDP, no API. License points: SDK kept current, trademark notice, only files the SDK documentation lists may be passed on, and a fixed-purpose appliance or locked/embedded Linux needs a commercial NDI license.
- **Multicast with SAP, AES67 optional** (owner): channels can go out as MPEG-TS over RTP multicast for VLC and decoders, announced with SAP. AES67 sound is a separate switch that only appears after it is switched on in Settings, because it needs a PTP network. It is separate from the sound of TR-10, which has NMOS.
- **TR-10 with NMOS, and OMT** (owner, December 2026: "send receive and mainly cross convert from all formats and protocols … into JPEG-XS and all IPMX standards according to the IPMX Specs. Of Course NMOS must be included"). Built as two more inputs and outputs of the same any-to-any design. **Naming rule:** only certified products may carry the name IPMX, so names, interface, logs and settings say "TR-10"; the token `IPMX` appears only where the SDP requires it.
- **Go with the standard library only, plain HTML/JS without a build step.** `web/hls.min.js` is hls.js 1.7.5 light.

## Plan

1. Master server and simple interface: **built, see below**
2. Automatic master and edge setup: on first start choose Master or Edge. The edge finds the master on the network or takes a typed address, shows "Connect to master", and the master shows "Accept". Edges fetch each channel once and share it. Viewers are spread over the edges, with failover. **Built, see below**
3. Website: player, several layouts and designs, visual page editor. **First version built, see below**
4. One-command Linux installer (**built, see Installation below**), logins, monitoring, load test with 100 viewers

## How it works

- `main.go` start and stop. `store.go` settings in `data/config.json`, input checks. `api.go` web API, sign-in, proxy for HLS and WebRTC on port 8080. `PUT /api/password` (master and edge) needs the current password (403 when wrong, so the page shows the error instead of the sign-in), checks it under the same lock and delay as sign-in, stores a new salt and hash, and ends every other session; the caller gets a new one.
- `probe.go` finds streams: joins multicast groups, then reads programs with ffprobe.
- `pipeline.go` decides per channel which FFmpeg programs run. `Manager.apply()` compares wanted and running and restarts only what changed. `proc.go` keeps programs running.
- `engine.go` writes the MediaMTX configuration and runs it. MediaMTX asks `authorize()` about every viewer; that is what makes the output switches work. Switching a format off also disconnects its viewers.
- Each channel has two engine paths: `live/<id>` with AAC sound (HLS, RTMP, SRT) and `rtc/<id>` with Opus sound (WebRTC). Video is converted once.
- H.264 that browsers can play is passed through. MPEG-2, interlaced video, and B-frames with WebRTC are converted.

### Unattended running (`care.go`, `calm.go`, `proc.go`)

The owner wants the server to run for years without reboots or maintenance, with memory, log and cache cycled while nobody watches (December 2026). README › "Running for years" lists what it does. For developers:

- **`Caretaker.run`** checks every 30 s: engine answers its API (`checkEngine`), memory of every program (`checkMemory`: the normal need is measured 10 minutes after the start; `procSpec.floor` is for programs whose need changes, the engine and the NDI sender), who watches (`audience`), fresh starts (`refresh`, `mayRefresh`), cleaning (`clean`), daily report line.
- **Multicast counts as "unknown"** for `refresh`: weekly at night only. This was a decision of the developer, not of the owner; `freshMulticast` and `isNight` change it.
- **The engine is not restarted while an encoder publishes** to it (some never reconnect), only when it hangs or leaks.
- **`proc`**: `restart(why)` ends one run; `onStdout` returns why it gave up (empty: the program ended itself); `onExit` gets the error, or nothing when the server ended the program. The log gets the exit status and the lines of the last 5 seconds: older lines are about something the program survived. An earlier version logged only the last line, which hid the cause of the preview fault below for hours.
- **`calmLog`** holds back repeats for an hour, per source; numbers do not make a message different. Use it for everything that can repeat.
- **Never hold a lock while waiting for the outside.** `Manager.apply()` holds `m.mu` and asks the engine, so the engine's client has a timeout; `secure()` reads API requests completely, with a time limit, before the handlers run (`changeChannel` used to read the body under the settings lock).
- **`pathReady`** reads the list of all paths, shared for 0.4 s. Asking MediaMTX for one path that does not exist writes an error to its log each time.
- **`Manager.status()`** is worked out at most once a second for all browsers.
- **Graphics chip:** `gpuGuard`, one for the input and one for the NDI sender of each channel. After three early failures in a row the processor works for 10 minutes, then `refresh` restarts the program for another try; each further failure doubles the pause up to a day (6 hours when the picture only stood still, which can also be the input's fault). A run of more than 45 s starts the count again, but when the chip is named as the reason of the end only a run of more than 10 minutes does. FFmpeg's stream labels (`[vost#0:0/h264_vaapi]`) name the encoder whatever the reason is, so they are removed before the message is judged.
- **New addresses:** Settings hold the address of the chosen network ports (FFmpeg and the sockets need it) and, filled in by the caretaker, their names (`inputPort`, `multicastPort`). When an address is gone for two checks and the port of that name has another one, `followPorts` takes it over. A port that is only unplugged changes nothing.
- **Clock steps:** `watchClock` restarts all inputs when the clock jumps by more than 10 s (machines without a battery clock, after NTP). MediaMTX puts the time of day into RTSP (RTCP), and FFmpeg readers with `aresample=async` or a constant picture rate fill the step: measured by a reviewer with an RTP sender, one hour's step gave an hour of duplicates. On the owner's server this happens at every start: DietPi's `fake-hwclock` sets the clock back to the last saved time although the machine has a clock chip, and NTP corrects it seconds later (25 s at the reboot test; the input was restarted and came back).
- **Engine configuration:** `mediamtx.yml` is written at every start of the engine (in `RUNTIME_DIRECTORY` when set, so also with a read-only disk), with the present public address. `setPublicHost` remembers what the engine has, and the caretaker calls it every 30 s, so a missed change is sent later.
- **An input reads the outputs after its wait** (`ingestSpec`): it may wait hours for its encoder, and WebRTC can be switched on meanwhile without a restart.
- **Player** (`player.js`): counts pictures to notice one that stands still (`framesDecoded` of the WebRTC connection, `totalVideoFrames` for HLS); `currentTime` of a WebRTC stream runs on without pictures, and `totalVideoFrames` stays 0 in Firefox with WebRTC. After two rounds over all servers it asks `/api/watch/<id>` again, because formats or servers may have changed.
- **Watchdog:** the unit is `Type=notify` with `WatchdogSec`; `watchdog()` reports only when `m.mu` can be had and the web interface answers.

**The preview fault (found on the owner's server, December 2026):** every few minutes to seconds the channel's FFmpeg ended with `[vf#1:0] Terminating thread with return code -5`. Intel's driver refuses to copy a picture to the processor (`hwdownload`: `Failed to download frame: -5`) when it could not decode it completely, so one damaged picture, picked for the preview, takes the whole channel down. That the encoder sends such pictures now and then is the likely trigger; none was caught in the act. `gpuPreview` therefore scales on the GPU first and downloads the copy. Reproduced on that server with clips damaged by FFmpeg's `noise` bitstream filter: before, 28 to 394 of 720 pictures came out; now all 720. The NDI sender's `hwdownload` got the same treatment.

### Edge servers (`edge.go`)

- `Config.Role` is `master` or `edge`, chosen with the password on the first start. Older configurations with a password or channels become `master`.
- **Finding:** the master sends a UDP broadcast every 2 seconds to port 8080 on every network port. The edge listens there and lists what it hears. A typed address works across routers. An edge that has not reached its master for a minute tries the masters it hears (`followMaster`): the pinned certificate is checked before anything is sent, **and the master must name the new address itself** (`addresses` in the sync answer). The certificate alone is not enough: a machine that only passes the connection on to the real master has it too, and FFmpeg, which does not check RTSPS certificates, would then give that machine the edge's key (found and reproduced by a reviewer). The same rule holds for an edge's new address (`followEdge`); an address a person entered (`Manual`) is never changed. A master known by name is not looked for.
- **Encryption (`certs.go`):** every server makes its own certificate (ECDSA P-384, 30 years) in `data/tls/self.*`. Edges talk to the master's HTTPS port 8443 with the TLS server name `polytron-edge-link`; for that name the master always shows its own certificate, even when browsers get an uploaded one (`data/tls/site.*`). The edge pins the fingerprint on first contact and refuses any other certificate afterwards (`linkTLS`), so after pairing nobody can pose as the master. A typed address is resolved over plain HTTP with `/api/edge/hello`, which only names the HTTPS port.
- **Pairing:** the edge makes a random key and sends a join request (`/api/edge/join`, open to anyone, at most 10 waiting, they expire after 10 minutes). Both screens show a four-digit code made from the edge's ID, key and the fingerprint of the certificate the edge saw; each side computes it itself. It catches a mix-up, but a machine in the middle that is present during pairing can try all 10,000 codes in a second. So pair on a trusted network; across the internet a VPN or a trusted moment is needed. A stronger pairing (longer code or a code typed on the edge) is a later item. When a person accepts it, the master stores the edge in `Config.Edges`.
- **Sync:** every 3 seconds the edge calls `/api/edge/sync` over the pinned HTTPS with `Bearer <edgeID>:<key>`. It reports its viewers and gets the channels back: only ID, name, on/off and outputs, never input addresses or push destinations. It answers 202 while waiting, 403 when declined and 401 when the edge was removed. An edge that has not reported for 15 seconds counts as offline.
- **Relay:** for each channel one FFmpeg on the edge pulls `live/<id>` from the master's RTSPS port 8322 as user `edge-<id>` with its key. Plain RTSP (8554) now listens on the network for RTSP viewers and encoders, but the internal password is only accepted from 127.0.0.1 and edge keys are meant for RTSPS. FFmpeg does not check the RTSPS certificate: this protects against listening, not against a machine in the middle, which could learn the key and then watch the channels (which are public anyway). It publishes `live/<id>` locally and, with WebRTC on, `rtc/<id>` with Opus sound. The sound is encoded to AAC again, because copying AAC from RTSP to RTSP made FFmpeg stall after about 9 seconds and MediaMTX then closed the connection. Edges never run pushes, previews or conversions.
- **Access:** `mayUse()` in `engine.go` accepts the internal password only from the machine itself (MediaMTX sends the client's `ip`). Edges may only read `live/<id>` of channels that are on, over RTSP(S), and only on a master. Removing an edge drops its RTSP and RTSPS connections by its address.
- **Public address:** `Config.PublicHost` on the master, and on an edge the host of its address for viewers (sent with every sync), go into MediaMTX `webrtcAdditionalHosts`. A change is applied with `PATCH /v3/config/global/patch`; HLS viewers keep watching.
- **HTTPS:** `-listen-tls` (default `:8443`) serves the same interface. Browsers get the uploaded certificate, or the own one with a warning. HTTP and HTTPS have a session cookie each (`session-http`, `session-https`): browsers do not let an HTTP page replace a `Secure` cookie of the same name, which made signing in over HTTP fail for a week after signing in over HTTPS. On an HTTPS page the player skips `http://` servers, which the browser would block.
- **Relays are always on** (decision): every edge fetches every channel that is on, so a viewer who moves to another edge plays at once. On demand would save bandwidth between master and edges but delay every first viewer. Reconsider with many channels and edges far away.
- Pushes and edge relays encode the sound to AAC again: copying AAC from MediaMTX's RTSP stalls FFmpeg's RTSP output and loses the sound in SRT/MPEG-TS.
- **Spreading viewers:** `/api/watch/<id>` returns a list of servers. On the master: online edges with the fewest viewers first, then the master itself (`""`). Each viewer sent to an edge counts at once, so a crowd is spread before the next report arrives. On an edge: itself, the other edges, then the master. `player.js` tries them in order: when a server cannot be reached it moves to the next one without trying HLS there. The watch page allows `connect-src` and `media-src` to any http(s) address for that. MediaMTX allows other origins by default.
- **HLS address balancing:** a request for `/live/<id>/index.m3u8` on the master without a query is redirected to the least busy edge, for VLC, TVs and other players that get a link. The player page adds `?direct` so its own choice stays.
- Output switches still work on edges: the edge checks its copy of the channels, and `apply()` drops viewers whose format was switched off.

### Website (`site.go`, `web/site.*`, `web/frame.*`)

- `Config.Site`: published, title, introduction, footer, layout (`theater`, `guide`, `wall`), theme (`dark`, `light`, `black`), accent colour, logo, corner bug (on, own picture or the logo, corner, size 4–30 %, visibility 20–100 %) and the channel list (order, shown, description). `withDefaults` fills what was never set and appends channels that are not listed yet, shown.
- Addresses: `/` is the website when published on a master, otherwise a redirect to `/admin/` (the administration, which used to be at `/`). `/site/` is the same page for the editor's preview. `/api/site` gives the website to visitors only when published; signed in it also lists hidden channels, so the preview can show them. `/api/site/preview/<id>` serves still pictures of shown channels. The website and `/watch/` may be embedded by other websites (no `frame-ancestors`), the administration may not.
- Pictures: uploaded as base64 JSON (at most 600 KB; PNG, JPEG, WebP or GIF; SVG is refused because it can carry scripts), stored as `data/site/logo-<random>` or `bug-<random>`, served from `/site/img/<name>` with a long cache. A picture is used only once the website is saved; saving deletes pictures the website no longer uses, so Cancel leaves nothing behind.
- Editor: a wide dialog with the form and an iframe of `/site/`. Every change is sent to the iframe with `postMessage` (same origin only) and shown without saving; the player keeps playing because its box is moved, not rebuilt. Channel order by drag and drop, or with the arrow buttons for keyboards.
- Player: `site.js` asks `/api/watch/<id>` for the servers, so the website spreads viewers over the edges like the player page. `frame.js` adds the corner bug and its own fullscreen button for the whole player box (the browser's own button would show only the video, without the bug; `controlslist=nofullscreen` hides it in Chrome; Firefox and iPhone keep theirs, and there the bug is not shown in fullscreen).
- The corner bug is drawn over the picture in the browser, not into the stream: burning it in would mean converting every channel, also those that are passed through now.

### Inputs (`store.go`, `probe.go`, `pipeline.go`, `engine.go`)

- Settings › "Network port connected to the Polytron" (`InputIP`) is only used to join multicast groups; unicast `udp://0.0.0.0:PORT` and `rtp://0.0.0.0:PORT` inputs listen on every port (FFmpeg would bind them to `localaddr` otherwise).
- `Channel.URL` is `udp://`, `rtp://`, `srt://`, `rtmp(s)://`, `rtsp://`, `http(s)://`, `ndi://MACHINE (Name)` or `push://<key>`. NDI names are not parsed as URLs (spaces, brackets).
- **Pushed (encoder) inputs:** `push://<24 hex>`; `settlePush` keeps the key on every save and makes a new one for `push` (new channel) or `push://new` (New stream key). Encoders publish to the engine path `in/<key>` over RTMP, SRT, RTSP or WHIP (`/in/` is proxied to MediaMTX's WebRTC port like `/rtc/`). `mayPublish` allows publishing only to `in/<key>` of an enabled channel with that key; nobody but the server's own programs can read `in/`. The ingest asks every 0.5 s whether the path is ready (`pathReady`) and shows "waiting for an encoder" until then; it then probes and reads `in/<key>` over internal RTSP like any input. `dropForbidden` also kicks publishers whose key is no longer valid.
- **NDI inputs:** `ndiProbe` runs `ndi-bridge probe` (size, frame rate, interlaced, alpha, sound) instead of ffprobe; `Program.ndi` marks it. `inputArgs` gives the placeholder `@NDI_INPUT@`, and `ffmpegCommand` runs FFmpeg through `ndi-bridge receive --source … [--audio] -- ffmpeg …`, which replaces the placeholder with two raw inputs (`rawvideo` UYVY or BGRA on fd 3, `f32le` on fd 4, without probing). Raw pictures are always encoded (`needsConvert`); interlaced NDI gets `setfield=tff` before yadif. The search accepts `ndi` (all sources, with still pictures through the same helper) and `GET /api/ndi/sources` fills the Edit dialog's list. `ndiLoop` refuses a channel whose NDI input is its own NDI output.
- **Timing in `ndi-bridge receive`:** NDI timestamps are when the sender handed a frame over, so they jitter. Frames within 2 frames and sound within 80 ms of where they belong are simply appended; bigger gaps (up to 10 s) are filled with the previous picture or silence, bigger jumps move time 0 for both. When no sound arrives for 200 ms it is filled with silence. Picture and sound use separate threads (allowed by the SDK), and only the sound thread writes sound: an earlier version that let the picture thread fill silence under a lock deadlocked while FFmpeg was still opening its inputs. FFmpeg must not probe the raw pipes (`-probesize 32 -analyzeduration 0`): it read 5 s of sound first, which stalled the picture.

### Outputs added for any-to-any

- `Outputs.RTSP`: viewers read `rtsp://server:8554/live/<id>` without a password. `viewers()` and `dropForbidden` skip RTSP sessions from 127.0.0.1 (the server's own FFmpeg programs), so a viewer on the server itself is neither counted nor dropped.
- Destinations (`pushFormat`): `udp://` (MPEG-TS, `pkt_size=1316`), `rtp://` (`rtp_mpegts`), `rtsp(s)://`, besides RTMP and SRT.
- `Multicast.Plain`: MPEG-TS straight over UDP instead of RTP; the SAP SDP then says `m=video <port> udp 33`.

### NDI (`ndi.go`, `tools/ndi-bridge`)

- One helper for both directions: `ndi-bridge check | list | probe | send | receive`. At start `detectNDI` runs `ndi-bridge check` (path from `-ndi`); it prints the NDI version and its own, or why NDI cannot run. The result goes to `/api/state` as `machine.ndi` / `machine.ndiProblem`; the tile's NDI switch is greyed out with that reason, and NDI inputs say it.
- **Discovery Server:** `Config.NDIDiscovery` ("host[:port],…", checked by `normalizeNDIDiscovery`). `setupNDIConfig` (at start) points `NDI_CONFIG_DIR` at `data/ndi` for every helper and `writeNDIConfig` writes `{"ndi":{"networks":{"discovery":…}}}` there (or `{"ndi":{}}`), on start and before `apply()` after Settings are saved. The sender key and the ingest key of NDI inputs include the setting, so they restart with it. With a Discovery Server NDI senders announce only there; finders use both it and mDNS. `ndi-bridge list` waits at least 2 s (answers from the server come later than mDNS) and the server asks for up to 5 s. Tested with the SDK's `ndi-discovery-server` on 127.0.0.1:5999: a sender registered only there was missing from the search without the setting and listed (and probed, 640×360 at 25 fps) with it; the channels' NDI senders restarted.
- `Outputs.NDI` per channel. `applyNDI` runs `ndi-bridge send --name <channel name> -- ffmpeg …` once the channel is live. FFmpeg reads `live/<id>`, deinterlaces (`bwdif`), and writes YUV4MPEG 4:2:2 to descriptor 3 and, only when the channel has sound, f32le 48 kHz stereo to descriptor 4. The helper repacks the picture to UYVY and the sound to planar float and sends them with `NDIlib_send_send_video_v2` / `send_audio_v3`, with synthesized timecodes and without NDI's own clocking (FFmpeg reading a live stream sets the pace).
- **On demand** (`send --on-demand`): the source is always offered; the helper starts FFmpeg when `NDIlib_send_get_no_connections` says somebody is connected and stops it 30 s after the last one left. It prints `receivers N` when that changes and at least every 5 s; `watchNDI` reads it for the viewer counts, notices a helper that hangs, and ends the helper when the channel stops, so the next one starts with arguments that fit the new input. The helper kills an FFmpeg that sends no picture for 15 s. `ndi-bridge check` prints the helper's own version on a second line; with an older helper the server leaves `--on-demand` out and says so in the log. `install.sh` builds an installed helper again when it finds the SDK.
- The helper loads the library with `dlopen` (`NDI_RUNTIME_DIR_V6` or the normal library path) and is built against the SDK headers only (they carry an MIT license). FFmpeg dies with the helper (`PR_SET_PDEATHSIG`), and the helper ends with FFmpeg's exit code, so the process manager restarts both.
- The pipe ends are moved above descriptor 10 before they are put on 3 and 4 (the pipes themselves get 3 to 6, which the first version overwrote), and the parent's readers keep the moved descriptors because the NDI library may already hold 3 or 4.
- AES67 of a channel without sound now says "the channel has no sound" instead of restarting.

### Multicast, SAP and AES67 (`multicast.go`, `aes67.go`)

- `Channel.Multicast` holds two switches and two groups ("address:port"). `checkMulticast` (run when channels are added or changed) gives a switched-on output without a group a group of its own (`239.255.20.x` video, `239.255.30.x` audio, port 5004, skipping groups that are inputs or in use). Like the Polytron, outputs may share an address on different ports; each takes its port and the next (RTCP). Refused: an address and port another output uses, or one the server receives from. Groups stay with the channel when switched off.
- Inputs: the Polytron sends one multicast address with a port per stream. FFmpeg binds each input to its group and port, so channels on one address do not see each other's packets (tested with the simulator's `GROUP=224.2.2.1` mode: three channels live from one address, and the search over `224.2.2.1:1234-1240` found all four streams).
- Video: one FFmpeg per channel follows `live/<id>` and sends `-f rtp_mpegts` with `pkt_size=1328`, `ttl` and `localaddr` from Settings. Picture copied, sound encoded to AAC again (see the AAC copy problem above).
- AES67: FFmpeg decodes the sound of `live/<id>` to raw s24be 48 kHz stereo on stdout (`-flush_packets 1`), and `sendAES67` paces it out in 1 ms RTP packets (payload type 97). RTP timestamps are samples since 1970 in TAI: the system clock plus the kernel's TAI offset (`adjtimex`), or 37 s when the kernel has none (logged). They match PTP only when the system clock follows the PTP grandmaster (linuxptp: `ptp4l` and `phc2sys`); the SDP says `ts-refclk:ptp=traceable` or the grandmaster from Settings, and `mediaclk:direct=0`. A buffer of about 60 ms evens out FFmpeg's pieces; once a second its lowest fill is compared with 20 ms and the difference evened out by skipping or repeating single sample frames (at most 1 %). AES67 runs only while `Config.AES67` is on.
- SAP: the `Announcer` (started in `main.go`) announces each running sender every 5 seconds (faster than RFC 2974 suggests, so VLC lists a channel quickly; it stays under 4 kbit/s), announces changes at once, and sends deletions when a sender stops, AES67 is switched off or the server shuts down. The SDP version is a hash of its content, the session ID a hash of the channel ID. `a=x-plgroup` groups the channels by server name in VLC.
- Edges never send multicast; their channel copies do not contain the multicast settings.

### Installation (`install.sh`, `Dockerfile`, `docker-compose*.yml`)

- **Both ways are kept** (owner, December 2026): a system service and Docker. The owner's server runs the service.
- `install.sh` installs and updates; it can be run again at any time. It needs Debian 13 or newer because of Go 1.24, and installs the graphics driver by the vendor of `renderD128`. The unit is `tools/polytron-webstreamer.service`: user `polytron` (groups `render`, `video`), data in `/var/lib/polytron-webstreamer`, `KillMode=mixed` so that the server can stop its FFmpeg programs before the engine.
- **A new MediaMTX version** must be changed in `install.sh` (version and the three checksums, from `checksums.sha256` of the release) and in the `Dockerfile`.
- Docker: the image contains the Intel driver (x86 only, no AMD driver). `/dev/dri` is in `docker-compose.gpu.yml`, because Docker refuses to start a container whose device does not exist.
- `ProtectHome=true` in the unit hides `/home`: an NDI runtime must be installed to `/usr/local/lib`, as the README describes, not used from a home folder.

### TR-10 (`tr10.go`, `tr10_coded.go`, `sdp.go`, `tools/tr10-bridge`)

- **Split:** Go decides what is sent and received, writes and reads the SDPs and runs the helper; the helper (C, one per stream) does packets, clock, RTCP info blocks and JPEG XS (SVT-JPEG-XS). `tr10-bridge check` prints its version, which must be the one `detectTR10` asks for. The specifications are the VSF TR-10 parts; TR-10-7 (H.264/H.265 in general) and 15-2/15-3 were drafts when this was written, so check them again.
- **Direct path:** a TR-10 sender reads the channel's input itself where a second reader costs the source nothing (`tr10Direct`), because `live/<id>` has been through H.264 with 8 bit 4:2:0. After three early failures it takes the finished stream.
- **H.264 and H.265:** the first FFmpeg gives raw pictures, the helper paces them to the clock and hands them to a second FFmpeg (`tr10Encoder`), which answers in FLV (IVF cannot carry H.264). VBR with an average of 80 % of the maximum: with a constant rate the encoder stays behind for good after a large key picture. Receiving makes a small MPEG-TS with the RTP times, so H.264 can be passed through.
- **Colours:** raw pictures do not carry them, so the encoder's filter starts with `setparams`. Without it FFmpeg takes them for SD, converts every picture (brightness 81 became 69) and needs six times the processor time. HD input that says nothing is taken for BT.709 (`in_color_matrix`).
- **HDR:** `tr10Colorimetry` announces PQ, HLG and BT.2020 as they are (they used to go out as SDR with changed colours), from the input's description, also when the finished stream is sent: `live/<id>` keeps matrix and curve. Nothing converts HDR to SDR.
- **Streams with HDCP** (`a=hkep`), and encrypted ones where they do not fit (no key, other mode, a channel for unencrypted streams), are refused where a new description comes in, at an NMOS activation and before receiving (`StreamInfo.refused`), but not in `checkTR10`: a description that is already saved must not block other changes. The helper ends when a sender's reports name a protection it was not started for (info blocks 0x0010, 0x0011).
- **Encryption (`tr10_pep.go`, `pep.c`):** TR-10-13 with protocol `RTP`, mode `AES-128-CTR` and a shared key of 128 bits; no ECDH, no other modes. In CTR mode **a counter must never come twice with the same key**: the key version counts up when a controller switches a stream on again or it gets another key, and the helper notes in its key file how far it may have counted, so that it continues behind that after a crash. That is why a new start of the helper must not write the file again; when the file is gone, the stream takes a new version. Over a restart of the server the keys stay, so that receivers go on by themselves (`data/tr10-streams.json`, section 13 of TR-10-13 allows it): each start has a range of 2^52 counter values of its own, and its number is on the disk before anything is encrypted. When that fails, or the file comes from another machine (`/etc/machine-id`; without that file, as in the Docker image, no machine is known), everything is new and the receivers must be connected again. Each version has a start value (iv) of its own, so one that could not be saved does no harm when it comes again. **A disk set back to an older state (a snapshot of a virtual machine) would use a range twice: delete that file then.** Secrets are only in `config.json` and in the helper's key files (`keys` in the runtime directory or in `data`, 0600), never in arguments, logs, `/api/state`, SDP, NMOS or on edges. Everything fails closed: without key or OpenSSL nothing is sent. The cipher has no check sum, so a wrong key shows only as a picture that cannot be decoded.
- **Silence arrives in lumps:** MPEG-TS packs up to 360 ms of nearly silent AAC into one block and holds the pictures back meanwhile. That is why the sender's buffer has 48 pictures.
- **Pace of the sender:** `send_picture` measures what a packet usually costs on the machine. A fixed 4 µs was too little for the owner's i3: the packets fell behind with every picture and ticks went without one. `arrived()` counts in that `choose()` may take a picture 3/4 of a period early, and the reserve grows faster when it is nearly used up. Before, 123 of 2,100 pictures were repeated and as many left out, without any packet lost; `late`, `repeated` and `dropped` in the helper's `stats` show it.
- **Activating again:** IS-05 demands that an activation is applied also when nothing changed. `tr10Again` restarts the helper then, unless it started less than 3 s ago (controllers activate picture and sound one after the other).
- **Description versions:** an SDP gets a new version only when its text changes; receivers reconnect on a new version.
- **`NMOS` (`nmos*.go`, `tr10_nmos.go`, `mdns.go`):** IS-04 v1.3 registered and peer-to-peer, IS-05 v1.1, IS-11 v1.0, BCP-002-01/02, 004-01/02, 006-01/02/03. No IS-08, IS-10, BCP-008; no sign-in, so port 8060 belongs on the media network only. Requests are read before `n.mu` is taken and answers written afterwards (`heldAnswer`), so a silent client holds up nobody.
- **Picture and sound with clocks of their own** (two devices without PTP, or sender reports from only one): when the sound belongs more than 2 s away from the arriving picture for 3 s, the helper places it by its arrival, with silence until then. Smaller differences are taken as meant. Tested with 0, ±1, ±5 and ±1000 s. FFmpeg would otherwise wait for sound for ever.
- **Watched by the helper:** no new picture from the source for 15 s, and an encoder that gives nothing for 15 s; it ends and the server starts it again.
- **PTP (`ptp.go`, `tools/ptp`):** `ptp4l` needs root, so it is a service of its own. The server writes `data/ptp-port` ("eth0 127"); `ptp.sh` checks that request (a port with a clock, a domain up to 127) and runs `ptp4l` with `clientOnly`. The server asks its read-only socket with `pmc`, and only a port in state SLAVE within 100 µs counts. The server may not write to `/run/polytron-ptp`: root writes there, and a link put there would let a compromised server overwrite any file. `pmc` gets its answers in the server's own runtime directory. Then the helper reads the port's clock (`--phc`), and SDP and NMOS name the grandmaster. Everything else runs on the machine's clock with `localmac`, which TR-10-1 allows.
- **Two networks (`tr10_paths.go`, `merge.c`), SMPTE ST 2022-7:** on when `TR10Config.SecondIP` is set; with one port nothing changes, also not in the helper's code path. Sending: encrypt, then the same packet on both paths; receiving: merge, sort, decrypt. `merge.c` waits 12 ms for a missing packet (`MERGE_WAIT`, class A plus some reserve; `linkOffset` in `nmos.go` counts it in). **What a port does right now never restarts a program and never changes the SDP or the number of NMOS legs**: those follow the settings only, `portOf` keeps the last known name and MAC, and the helper opens a socket again by itself (a port that is gone each second, a quiet one every 10 s, because the kernel forgets the group with the port). With two ports the PTP clock is kept for 2 minutes when the first port loses its cable. `videoPathOff`/`audioPathOff`/`pathOff` are what a controller set with `rtp_enabled` for one leg; both off is `videoOff` and so on. Only that makes a new key version, a single leg does not. State goes from the helper as `sent_paths` and `received_paths` through `pathWatch` to the tile. An NMOS change to one leg restarts the helper for both. Two copies in one section with SSRCs of their own (`a=ssrc-group:DUP`) are not merged: only the first is received. A receiver whose sound (or picture) comes over one port only does not start while that port is missing.
- **Not built:** HDCP, FEC, USB, InfoFrame, AES3. `hevc_vaapi` writes no HRD data.

### OMT (`omt.go`, `tools/omt-bridge`)

- An own implementation of the protocol, with libvmx for the pictures; the server finds and announces sources with mDNS itself. Works like the NDI sender, also on demand. `rawSender` in `ndi.go` is shared by both. `omt_discovery.go` is the client of OMT's discovery server (Settings › OMT); as in the original library it replaces mDNS. Its texts go out without a final NUL. Tested with the original server program: found by a second client, moved to another port, taken back, and gone when the connection ends (`OMT_DISCOVERY=host:port go test -run TestOMTDiscoveryServer`).

### FFmpeg findings that apply to every input and output

- **Scheduler:** FFmpeg 7 holds back an input whose output is more than 100 ms ahead of the slowest one, here the preview with a picture every 2 seconds. Inputs with picture and sound in separate pipes came in bursts of up to 1.9 s. Cure: two outputs to `-f null` with `setpts=PTS-60/TB`, and `-threads 1` for the preview. **Not when the picture is passed through** (H.264 over TR-10): only key pictures are decoded then, so such an output moves once a second and holds up the sound. The engine got a second at once, dropped packets for readers ("reader is too slow") and pictures broke. There the preview is moved a day ahead instead (`setpts=PTS+86400/TB`): longest wait 95 ms instead of 961 ms.
- **RTMP to the engine** needs `-flush_packets 1`.
- **`scale_vaapi` hands on the decoder's own picture when nothing changes**, and fetching a damaged one ends FFmpeg (3 of 600 pictures came through). `vaapiCopy` (`out_range=tv`) makes it write a new one (all 600). This fix alone was installed on the owner's server on 29 December 2026.

### Installing the helpers

- `tools/helpers.sh` builds both with their libraries at fixed commits, on Debian and Alpine. `install.sh` runs it only when its `--stamp` changed, and goes on without them when the build fails. For a newer library change the commit there, and run the tests.

## TR-10, NMOS and OMT tested (December 2026)

- **On the owner's Intel server**, two servers in network namespaces connected over NMOS, 1080p50 with sound, next to the live channel: H.264 and H.265 live after 5 s; 75 s with every flash and beep, no packet lost, no picture missing or damaged at the second server, sound 0 to 30 ms before the picture (one value of +18 ms). Uncompressed 720p25 (477 Mbit/s) within 1 ms. JPEG XS (427 Mbit/s) sent to a plain receiver on the same machine: 1.8 million packets, none lost; with numbered pictures, 2 or 3 of about 2,000 were repeated and 1 or 2 left out after the first 5 s (H.264: 0 and 1). **Sending and receiving JPEG XS 1080p50 at once is too much for this i3** (96 % busy, pictures dropped).
- Processor time per 1080p50 stream there, in shares of one of the four threads: sending JPEG XS about 170 %, H.264 90 %, H.265 100 %; receiving JPEG XS about 120 % with the conversion to H.264, H.264 15 % (passed through), H.265 115 %.
- **With the rights of the service** (user without capabilities, `LimitRTPRIO=25`), JPEG XS 1080p60 sent and received in WSL: real-time priority works; with the buffers of `tools/sysctl.conf` 0 of 678,000 packets lost, with the system's 208 KB 437.
- The test source must send evenly: FFmpeg's `-re` sends UDP in bursts that overflow the input's buffer (0 to 30 of 3,700 pictures missing at the first server; none with `bitrate=…&burst_bits=…`).
- **Colours:** four known colours through all four formats and two servers arrive exactly, with and without colour information in the source.
- **Other software:** uncompressed pictures received by FFmpeg are exact to the last bit; GStreamer 1.26 receives them too, and the sound. H.264 and H.265 were exchanged with FFmpeg in both directions. OMT was compared with the original library.
- **Fuzzed** with ASan and UBSan: about 80 million packets through the receiving path; the OMT helper and the SDP reader too.
- **PTP:** `ptp4l` against a master in a namespace with software time stamps (found, lost, other domain), and the helper reading `/dev/ptp0` of the owner's server. A real lock onto a PTP clock was never tested.
- `install.sh` twice in a fresh Debian 13 container: 58 s, then 2 s.
- **Official NMOS tests** (IPMX package of the AMWA tool, `alabou/nmos-testing` `7ce6e8f`, each suite with a server of its own in a namespace; `run_conformance.sh` of the `nmos-framework` skill). Passed / failed: IS-04-01 54/0, IS-05-01 61/0, IS-05-02 54/2, IS-11-01 83/0 (25 not possible without HDMI ports), BCP-004-01 30/0, BCP-004-02 30/0, BCP-006-01 23/0. The two want a sender to accept a unicast target; TR-10-8 section 7.r asks for multicast, so `destination_ip` refuses it. It found faults the own script had missed: the next registry was looked for only after the first had failed, and then got everything anew (now `lookout` knows all registries beforehand and asks with a heartbeat first); "auto" stayed in `/active` when nothing changed; a receiver switched off still named its sender; sender capabilities had no version. Not run: TLS, unicast DNS-SD, IS-04-03, the packet captures of the TR-10-1 test plan.
- **NMOS:** 165 checks of an own script (all APIs against the AMWA schemas, registry over mDNS, planned and repeated activations). The node was compared with TR-10-8:2026 section 7: IS-08 is only for devices with channel mapping; IS-09, IS-10, IS-12, IS-13 and BCP-008 are not asked for.
- **Not tested:** any TR-10 or ST 2110 device, a real NMOS controller or registry product, multicast of this size through a real switch, JPEG XS with another maker's receiver, Quick Sync.
- **Encryption:** the key vectors of TR-10-13 and NIST; two servers with JPEG XS, uncompressed, H.264, H.265 (PQ) and sound: exact colours, 8.000 bits per byte on the wire, senders and receivers killed, 0.5 % loss, channel off and on, wrong key. Behaves like the unencrypted streams in each case. Official suite BCP-005-03-01: 35 passed, none failed (JPEG XS and H.264). With encryption on, IS-05-02 test 18 fails rightly: it offers an unencrypted stream. Not tested: another maker's device. (At 0.5 % loss uncompressed video gives no signal, encrypted or not: nearly every picture misses a packet.)
- **Encryption on the owner's server** (29 December 2026, `install.sh` over the running version, tests in namespaces next to the live channel): H.264, JPEG XS and H.265 at 720p25 with exact colours and sound at a second server; 1080p50 to a plain receiver without a lost packet. It costs 4 % of a thread for JPEG XS (sender 104 % instead of 100 %) and nothing measurable for H.264. Service killed: up again after 6 s, the encoder's channel started 4 s later. The way back was rehearsed (`/root/polytron-before-tr10/rollback.sh`, 6 s, every file as before).
- **Reviewed** by four independent readers, each finding checked by another one; nine faults were found and fixed (keys reused after a failed write and a restart, copies in Docker, old settings that undid a change, and smaller ones). Fuzzed with encryption: 16 million packets.
- **Docker image** built with `buildah` (the normal `Dockerfile`, 60 s) and run in a namespace: helpers start, a channel went out as JPEG XS, came back over NMOS and played over HLS. Not run: Docker itself, `docker-compose*.yml`, a graphics chip in the container.
- **Two networks** (29 December 2026, WSL, two servers with two virtual cables, JPEG XS and encrypted H.264 with sound over NMOS): cable 2 pulled, network 1 losing everything and cable 1 pulled, each and back again: no picture missing in the 41 s recorded over the first two, same programs and same SDP throughout. The same on the owner's server (namespaces, 720p25, each cable pulled in turn, 35 s recorded): no picture missing, 43 % of the machine for JPEG XS sent and received, 25 % for encrypted H.264; `install.sh` over the running version, and the way back rehearsed (`/root/polytron-before-two-networks/rollback.sh`, 7 s). The helpers alone: 1 % loss on both networks left 33 of 324,000 packets missing; addresses removed, networks replaced, the second one appearing later: nothing lost. The seven official suites with two ports give the same numbers as with one. With encryption too; BCP-005-03-01 then warns about a "duplicated iv": it compares the two paths of one sender, which TR-10-13 wants to be the same (picture and sound differ). Four readers reviewed the change, others checked their findings: 14 small faults fixed (a path that drops packets counted as working, a receiver connected before the second port came stayed on one path, and the like). Fuzzed with two paths, plain and encrypted. Not tested: two real switches, another maker's device, networks with more than some milliseconds between them outside of a simulation.
- **HDR:** four colours as HEVC 10 bit in PQ, HLG and BT.2020 through JPEG XS, H.264, H.265 and uncompressed, read directly and from the finished stream: exact values and labels at a second server.

## Tested on a real Intel server (December 2026)

DietPi (Debian 13), Intel i3-7100U with HD Graphics 620 (Kaby Lake), FFmpeg 7.1.6, `intel-media-va-driver-non-free` 25.2.3.

- `install.sh` as a first installation (service, user and programs removed before; the Debian packages were already there) and as an update: the data stays. It refuses to run when port 8080 is in use.
- The start-up test finds `vaapi` with the whole GPU chain for H.264 and MPEG-2. Quick Sync (`intel`) does not work on this chip, so the automatic choice takes VA-API.
- 10 s of 1080i test picture, converted with the arguments of `videoArgs`: 0.7 s of processor time on the GPU against 11 s (MPEG-2) and 12 s (H.264) with libx264. SSIM between both results 0.96, colours and picture correct.
- Docker: the container built and ran without the GPU. In a separate container `h264_vaapi` encoded a test picture with Alpine's `intel-media-driver`. The present `Dockerfile` with the driver and `docker-compose.gpu.yml` have not been built or run.
- Not tested: a channel from a Polytron, several channels at once on the GPU, Intel chips with Quick Sync, AMD, ARM.

## Unattended running tested (December 2026)

In WSL as a systemd service in a network namespace of its own (the unit with `NetworkNamespacePath`), an RTMP encoder channel (H.264 with B-frames), an MPEG-2 UDP channel and one whose encoder never comes; and on the owner's Intel server, also in a namespace.

- **Killed** (`kill -9`), until every channel and NDI source was back: input 6 s, NDI helper 1 s, engine 10 s, server 30 s (16 s of it is the start-up test of an NVIDIA chip; the Intel server is ready after 2 s).
- **Frozen** (`kill -STOP`): input 28 s, NDI helper 32 s, engine 102 s, server 88 s with `WatchdogSec=40s` (the unit has 3 minutes).
- **A request that stops in the middle** (saving a channel): others are not held up, and the server ends it after 60 s. Saving while the engine is frozen takes 5 s.
- **Idle cycles**, with the times in `care.go` cut to seconds: channels get their fresh start one after the other, the engine stays while an encoder sends, and without one it is restarted too (live again after at most 18 s). A channel watched over HLS, over NDI or on an edge was left alone; an edge that only fetches does not count as a viewer.
- **Leaks:** 41,950 web requests, 471 NDI connections and 24 SRT viewers in 50 s: server 14 → 15 MB, engine 51 → 53 MB. Open files and threads stay level.
- **NDI on demand:** the first picture reached a receiver in less than 3 s; FFmpeg ended 30 s after it left. On the Intel server, 1080p60 to one receiver on the same machine: about 110 Mbit/s, helper 64 % and FFmpeg 54 % of a core; nothing when nobody receives.
- **Damaged pictures** on the Intel server (live RTMP stream, `noise=amount=20000`): the old version stopped 5 times in 38 s, the new one not at all.
- **Player with real video** (Chromium over WebRTC and HLS, Firefox over HLS, 64 s): no reconnect in normal use. With the channel's input frozen all players showed the picture again within 3 s of its return; a WebRTC connection without a picture was replaced after 33 s.
- **New addresses for master and edge at once** (namespaces, addresses changed with `ip addr`): multicast went out again after 49 s, the edge found its master after 68 s, and the master sent viewers to the edge's new address after 128 s.
- **Read-only disk** (tmpfs remounted): the server starts and the channel plays. **Engine killed** after the public address was changed: the new engine has it.
- **Engine killed four times**, each time about 10 s after the channel was back, with the conversion on an NVIDIA chip: the chip stays in use (before the stream labels were removed, the processor took over after the third).
- **Firefox over WebRTC** on the owner's server (1080p60): 58 pictures per second, one connection in 45 s; with the count of its decoded pictures held still in the test, a new connection after 13 s.
- **NDI over the real network** (owner's server to a laptop on Wi-Fi, 1080p60): 60.1 pictures per second for 45 s, about 67 Mbit/s, helper 45 % and FFmpeg 40 % of a core; nothing before the receiver connected.
- **Format switched under an open page:** from WebRTC only to HLS only, and a channel that was off when the page was opened: the pages play by themselves. Quick clicks on the website leave one player.
- **Two hours on the owner's server** with the real encoder (1080p60, VA-API): no restart, no error; server 18 MB, engine 98 MB, input 173 MB, level from about half an hour on.
- **Reboot of the owner's server** (`systemctl reboot`, once): sign-in over SSH after 35 s, web interface after 38 s, the encoder's channel after 52 s, all without help; same settings and address, no failed units. The encoder sent a black picture and silence at that time, so only the picture rate (60 per second over HLS) was checked, not the content.
- The rollover of the MPEG-TS clock (every 26.5 hours) passes through FFmpeg without a gap.
- Not tested: years, a real graphics driver failure, Docker with the new settings, a server that starts after a power cut.

## Tested with simulated channels in a cloud container

- `docker compose --profile test up --build` with five test channels: MPEG-2 SD interlaced, H.264 1080 interlaced, H.264 720p and one stream with two MPEG-2 programs.
- Search, previews, adding channels, renaming, addresses, output switches and error messages in Chrome.
- Playback in Chrome over WebRTC and HLS. RTMP and SRT were read with ffprobe, RTMP push was sent to a second MediaMTX. SD keeps its 16:9 shape.
- A format that is off refuses viewers, and switching it off disconnects them. Strangers cannot publish.
- After a signal loss a channel shows "No signal" and was live again about 13 seconds after the signal returned.
- `go test ./...` covers address ranges, access rules and the conversion decision.

## Website tested in WSL (Chromium)

- Published through the API and in the editor. Before publishing `/` leads to `/admin/` and `/api/site` refuses visitors; afterwards `/` is the website, `/admin/` the administration, and a hidden channel and its still picture stay hidden.
- All three layouts with the three designs: logo, title, introduction, footer, channel cards with Live tags and still pictures. The video plays (WebRTC, 1280×720 and 1024×576) with the corner bug; in the TV wall the player opens on top.
- Editor: typing a title, choosing another layout, design and corner, and moving a channel down all showed in the preview before saving, while the video kept playing; Save stored them and the public page showed them.
- Refused: SVG pictures, a colour that is not #rrggbb. `go test` covers the defaults, the order of channels and the checks of the website.
- Not tested: Safari and iPhone, Firefox's fullscreen, a real logo, many channels on the website, and the load of still pictures (every visitor loads one per channel every 30 seconds from the master).

## Browsers compared (December 2026)

All screens (administration, dialogs, edge, website, player page; 1280 and 390 pixels wide) with made-up channels in Playwright's WebKit, Firefox and Chromium on Windows: the sizes of all elements were compared and the screenshots looked at.

- Safari's engine needs: `appearance: none` on `select` with an own arrow (`--arrow`), a written-out width for `.preview` (it works out `aspect-ratio` without the negative margins), and `-webkit-` before `backdrop-filter` and `user-select`. Fields have 16 px text on iPhone and iPad, otherwise Safari zooms in.
- A grid `gap` on `<details>` does not reach its content; use margins.
- Not tested: Safari itself on a Mac, iPhone or iPad, the blur behind dialogs (only Chromium showed it), playing video.

## NDI tested in WSL (NDI SDK 6.4.0.2 for Linux)

- `ndi-bridge check` (then still called `ndi-send --check`) without the runtime says it is not installed; with `NDI_RUNTIME_DIR_V6` it prints the version, and the server shows the switch.
- Switching NDI on for three channels made `SERVER (Test SD)`, `(Test 720p)` and `(No Sound)` appear in NDI discovery; switching one off removed the source and ended its helper and FFmpeg.
- A test receiver built with the SDK got Test SD (MPEG-2 SD interlaced, converted) as 1024×576 UYVY at 25.03 fps, aspect 16:9, 48 kHz stereo with the 440 Hz test tone, picture and sound timestamps both spanning 15 s. A picture-only 720p50 channel arrived as 1280×720 at 50.04 fps without sound. Saved pictures had the right colours.
- Load per channel: helper 4–9 % and FFmpeg 7–18 % of one core (SD and 720p).
- Not tested: NDI Studio Monitor, vMix or OBS, and lip-sync over hours. (One receiver on another machine and the bandwidth: see "Unattended running tested".)

## Any-to-any tested in WSL (demo master, MediaMTX 1.23.0, FFmpeg 7.1, NDI 6.4.0.2)

- **Encoder inputs:** three channels for encoders showed "waiting for an encoder"; FFmpeg sent 720p H.264 with AAC over RTMP, SRT and RTSP to their addresses, and each went live (the first about 11 s after the sender started, mostly probing) and played as HLS and RTSP. A wrong stream key was refused by the RTMP server. **WHIP:** Chromium sent a canvas picture and a tone with WebRTC to `/in/<key>/whip`; the channel went live with VP8 and Opus, converted to H.264 and AAC, and played as HLS.
- **NDI input:** `ndi-bridge receive` of the demo's own NDI output, 30 s into a file: 25 fps, sound 30.00 s long with the 440 Hz test tone and only 2 breaks; the writer's counts show the one gap filled and the one cut both in the first 10 s, and picture and sound written within 20 ms of each other at 10, 20 and 30 s (counts, not measured in the file). As a channel: live after 3 s, played as HLS and RTSP (H.264 1024×576 with AAC). The search `ndi` found all three sources with still pictures; a channel receiving its own NDI output was refused.
- **Owner's examples in Chromium:** UDP → WebRTC (Sträußelsaal over WHEP, 1280 wide, playing) and NDI → HLS (the NDI channel with only HLS on, 1024 wide, playing).
- **Outputs:** plain UDP multicast received with ffprobe, announced as `m=video 5010 udp 33` and played by VLC 3.0.24 from its SAP list (H.264 720p and AAC, 440 frames, nothing corrupt). A `udp://127.0.0.1:6000` destination arrived. An RTSP viewer from the network address was counted and disconnected when RTSP was switched off. RTMP in → NDI out arrived at 25 fps with the sender's tone.
- **On the office network (WSL mirrored networking, the laptop's address):** the owner's RTMP encoder on another machine arrived. SRT push and unicast UDP (`udp://0.0.0.0:5000`) sent to the network address went live and played as HLS. NDI discovery found a source on another machine (a Mac Studio, 1920×1080 at 60 fps, probed). The simulator and the multicast outputs were kept on a dummy interface (`sim0`, chosen as both network ports in Settings): on the network card only IGMP was seen.
- Not tested: edges after the change to `mayUse` and the RTSP address (the edge unit tests pass), OBS, vMix and hardware encoders, receiving an NDI source from another machine as a channel, other NDI vendors (camera NDI, NDI HX), lip-sync over hours, WHIP across NAT, and a source with an alpha channel (BGRA) or interlaced NDI.

## Multicast tested in WSL (same setup as the edges below)

- Master sending on the virtual switch, receivers in namespace e1.
- **SAP:** all sessions arrive every 5.0 s with the right origin, and TTL 4 on the wire. Deletions arrive when AES67 is switched off (only the audio session) and when the master stops (all).
- **VLC 3.0.24** (as `nobody`, `--services-discovery sap`) lists "Network streams (SAP) › server name › Test SD, Test 720p, Test 720p (audio), Test HD" and played Test SD by name: H.264 1024×576 at 25 fps with AAC sound.
- **FFmpeg** from the announced SDPs: every channel with its service name, picture and sound. 60 seconds of three channels: no RTP packet lost.
- **AES67:** 60,001 packets in 60 s, none lost or silent, 300 bytes each, payload type 97, timestamp +48 each, mean spacing 1.000 ms (99 % within 1.37 ms). The test tone arrives at the right pitch. The timestamps are within 0.6 ms of the receiver's TAI clock (sender and receiver on the same machine, so this checks the arithmetic, not PTP). FFmpeg decodes it from the SDP as L24 48 kHz stereo.
- The interface in Chromium: switches, AES67 hidden while off, PTP field, group fields, refused groups, Addresses.
- Two simulators sending to the same input group by mistake made the timestamps jump, and the multicast sender then stopped with "non monotonically increasing dts" and restarted. A real Polytron sends each group once.
- All runs chose the multicast network port in Settings. "Automatic" follows the routing table (usually the default route), which was not tested; on a server with several ports choose the port.
- Not tested: a real decoder or AES67 device (Dante in AES67 mode, Ravenna), PTP with linuxptp, real switches with IGMP snooping. The MPEG-TS has no constant bitrate (no `muxrate`); some hardware decoders want that.

## Edges tested in WSL (Debian 13, MediaMTX 1.23.0, FFmpeg 7.1, 16 cores, NVIDIA chip)

- Master in the normal network and two edges in network namespaces (`ip netns`) on a virtual switch. This gives each its own ports without Docker. Three channels: MPEG-2 SD interlaced, H.264 1080i, H.264 720p.
- Both edges found the master by broadcast. Connect, the code on both sides and Accept in the real interface in Chromium. Strangers cannot accept. Decline: the edge shows it, and the request cannot be accepted afterwards. A typed address is moved to HTTPS by itself.
- **Encryption:** a capture on the switch showed only TLS (8443) and RTSPS (8322) between edge and master; neither the key nor channel names appear in it. Plain RTSP was refused from the network (before RTSP output existed; now it is refused unless the channel's RTSP output is on). Uploading a browser certificate did not disturb the edges.
- **Load:** 100 simulated HLS viewers (a Go program that fetches playlists and segments like a player) opened the master's HLS address and were split 50/50 over the two edges. 390 Mbit/s in total, no failures, no viewer waited more than 3.3 s for a new 2-second segment. Each edge used about a quarter of one core for 50 viewers; relaying three channels costs about 13 % of one core when idle. The master served no viewers.
- **Browser:** 8 players at once on the master's watch page were split 4/4 over the edges and all ran at 25 pictures per second, 1080i included (WebRTC). The SD channel converted with `h264_nvenc` plays 16:9 (1024×576). When edge 1 was killed, its four players moved to edge 2.
- The public address shows up as a WebRTC candidate on the master and, from the address for viewers, on the edge.
- HTTPS with an uploaded certificate (checked with curl and openssl), a key that does not fit is refused, the session cookie is `Secure`. The watch page over HTTPS skips the plain-HTTP edges and plays from the master.
- SRT push reaches a receiver with picture and sound (before the fix, without sound).
- Both channels ran on the edge without interruption. HLS from the edge with the master's page as the origin; CORS headers are correct.
- Chromium played the watch page served by the master over WebRTC from the edge. After the edge was killed, the player continued from the master after about 6 to 8 seconds.
- Viewers on the edge are counted on the master. The plain HLS address on the master redirects to the edge, and FFmpeg played it.
- Switching HLS off on the master made the edge refuse HLS within seconds.
- RTSP on the master refuses strangers, unknown edges and the internal password from the network (strangers now get channels whose RTSP output is on).
- Removing an edge ends its connections at once. Disconnecting on the edge removes it on the master. A restarted edge reconnects by itself. An edge that is not connected can become a master.
- `go test ./...` also covers the access rules for edges, the order of servers and how a crowd of viewers is spread.
- By the way: WSL on a laptop with an NVIDIA chip found the `nvidia` encoder, and the MPEG-2 SD test channel was converted with `h264_nvenc` and went live with a correct preview. Its playback was not checked.

## Load (WSL, demo with 4 channels, December 2026)

Measured per role over 30 s (shares of one core; RAM as RSS), before and after the optimisation:

| | before | after |
|---|---|---|
| App (without simulator) | 236 %, 2.5 GB | 110 %, 1.9 GB |
| Conversion (3 channels on NVENC) | 72 % | 23 % |
| NDI outputs (4 channels, FFmpeg and helper) | 140 % | 71 % |
| Simulator | 60 %, 1.06 GB | 2 %, 0.23 GB |
| GPU / its encoder | 26 % / 36 % | 6 % / 11 % (decoder 10 %, GPU memory 310 → 941 MB) |

- **GPU chain** (`gpuChain`, `hwInputArgs`, `hwFilter`): with a hardware encoder, decoding, deinterlacing (`yadif_cuda`, `deinterlace_vaapi`) and scaling (`scale_cuda`, `scale_vaapi`, which take `dar` too) stay on the GPU; the preview downloads only its picture every 2 s. Intel decodes and filters through VA-API; Quick Sync then encodes after `hwmap=derive_device=qsv`. `detectChains` tries each chain at start on 2-second interlaced H.264 and MPEG-2 clips, including the preview's download, and fills `hwChains`; only those combinations use it. 1080i: 31 % → 7 % of a core; SD: 15 % → 6 %. Decoding on the GPU and copying the pictures back saved nothing (1080i: 1.15 s instead of 1.23 s of CPU), so only the whole chain is used.
- NVENC preset `p2` instead of `p4`.
- **NDI:** FFmpeg sends progressive 4:2:0 and the helper hands it to NDI as I420 without repacking (4:2:2 still works). The deinterlacer only runs when the channel passes interlaced pictures through. Above 1080p30 the GPU decodes (1080p60: 50 % → 18 % of a core); below, 2 threads, because each CUDA FFmpeg holds about 200 MB (85 MB with 2 threads).
- UDP inputs: `fifo_size` 280000 packets of 188 bytes (52 MB per input) → 50000 (9.4 MB, about 4 s at 20 Mbit/s).
- **Simulator:** encodes each channel once into a 30-second file and loops it with `-c copy`; timestamps run on across the loop (45 s checked, no step back).
- The demo's NDI sender for 1080p60 overflowed the 208 KB default UDP send buffer about once a second (`SndbufErrors`); `net.core.wmem_default=1048576` and `wmem_max=8388608` stopped it (0 in 20 s). README recommends it for NDI.
- **GPU resets:** Windows logged three NVIDIA driver resets (TDR, `nvlddmkm` 14/153) in about 75 minutes: one before the change, two within a minute right after a restart with the GPU chain. Every process on the GPU died and the server restarted them within about 10 s. Not seen in the 10 minutes measured afterwards; watch it on the real server.

## Not tested or not finished

- Never run against a real Polytron or a real network with several ports.
- Hardware conversion: NVIDIA worked in WSL (see above and "Load"), VA-API on a real Intel server (see above). The Quick Sync chain (`intel`) is built to FFmpeg's documentation and unit-tested, but never run; it needs a newer Intel chip. VA-API through Mesa's D3D12 driver does not start in WSL ("failed to retrieve device information"). The Docker container has no NVIDIA or AMD support.
- WebRTC across the internet is untested; viewers behind strict firewalls may need a TURN server (`webrtcICEServers2`), for which there is no setting.
- HTTPS certificates are uploaded by hand; there is no automatic Let's Encrypt (the standard library has none).
- Pairing is safe only on a trusted network (see Pairing above).
- If port 8443 is taken, the server runs without HTTPS and logs it; edges then connect over plain HTTP.
- Everyone who knows a channel's address can watch it. There are no viewer logins.
- Edges: never on real machines, only namespaces on one machine. 
- Edges: a page on HTTPS only uses edges with an `https://` address for viewers and a certificate of their own.
- Edges: if the master fails, viewers who are already watching on an edge keep watching while the edge still has the stream. New viewers need the edge's own address, because the player page and the server list come from the master.
- RTMP and SRT are not spread; each device stays on the server whose address it has.
- The load test used simulated HLS viewers and 8 browser players, not 100 real browsers, and no real network. HLS in Safari is untested.
- With four processor cores shared with the simulator and Chrome, 1080p WebRTC reached only 12 pictures per second; with 16 cores it reached 25.

## Next steps

1. Try it with one real Polytron channel and compare the picture, sound and format shown.
2. Build and run the Docker setup with `docker-compose.gpu.yml` once, and measure several channels at once on the GPU.
3. Test edges with real machines: two or three edges, viewers on the internet with HTTPS and the public address, and an edge behind a router.
4. Try TR-10 with a real device and an NMOS controller, on a switch with IGMP snooping, and with a PTP clock.
5. Try multicast with a real decoder, and AES67 with a real device on PTP (linuxptp on the server).
6. Website: try it with the real logo and channels; maybe more layouts, fonts, a schedule, and the corner bug burned into the stream for RTMP/SRT/multicast if needed.
