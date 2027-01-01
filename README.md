# Polytron Webstreamer

Receives TV channels from a Polytron headend over UDP multicast and offers them as HLS, WebRTC, RTMP, SRT and RTSP, on a website of its own, as multicast with SAP, and as NDI, OMT and TR-10 (JPEG XS, uncompressed, H.264, H.265, with NMOS) on the local network. Besides the Polytron it takes NDI, OMT and TR-10 sources, streams it fetches (SRT, RTMP, RTSP, HLS) and streams that encoders send to it (RTMP, SRT, RTSP, WebRTC); every input can go out in every format. Everything is set up in a web interface.

## Run it

You need a Linux machine that is on the same network as the Polytron. Install the server directly or with Docker, not both at once on one machine: they use the same ports.

**Directly, as a system service** (Debian 13 or newer, also DietPi):

```sh
sudo apt install git
git clone https://github.com/DHPKE/PolytronWebstreamer
cd PolytronWebstreamer
sudo sh install.sh
```

This installs FFmpeg, Go, MediaMTX and, for Intel or AMD graphics, the driver; then it builds the server with its helpers for TR-10 and OMT (some minutes the first time) and starts it, also after every reboot. Build tools that were not on the machine before are removed again at the end; `KEEP_BUILD_TOOLS=yes sh install.sh` keeps them.

- Update: `git pull && sudo sh install.sh`. The settings stay.
- Log: `journalctl -u polytron-webstreamer -f`
- Settings and data: `/var/lib/polytron-webstreamer`
- Own start options: `sudo systemctl edit polytron-webstreamer`

**With Docker** (with the Compose and Buildx plugins):

```sh
docker compose up -d --build
```

On a machine with an Intel graphics chip, let the container use it for video conversion:

```sh
docker compose -f docker-compose.yml -f docker-compose.gpu.yml up -d --build
```

- Update: `git pull`, then the same command again.
- Log: `docker compose logs -f`
- Settings and data: the folder `data`

To move from Docker to the system service with all settings, run in the project folder:

```sh
docker compose down
sudo mkdir -p /var/lib/polytron-webstreamer
sudo cp -a data/. /var/lib/polytron-webstreamer/
sudo sh install.sh
```

### First start

Open `http://<address of the machine>:8080` (the administration; once the website is published it is at `/admin/`), choose **Master** and a password, press **Add channels** and enter an address such as `224.2.2.1:1234`, several ports such as `224.2.2.1:1234-1250`, or several addresses such as `239.1.1.1-20:1234`. To change the password later: **Settings → Change password** (on an edge: **Password**); it asks for the current one and signs out every other browser.

If the machine has several network ports, choose the one connected to the Polytron under **Settings**.

The Polytron sends each stream to a multicast address and port, often one address with a different port per stream. Search for them with a port range such as `224.2.2.1:1234-1250`. Each channel's input (UDP or RTP, address and port) can be changed later under **Edit**; the tile shows where it receives from.

### Inputs and outputs

Every input is turned into one stream on the server, and every output is made from that stream, so any input works with any output.

| Input (Edit → Input → Type) | How |
| --- | --- |
| UDP, RTP | Multicast or unicast MPEG-TS, address and port, as the Polytron sends |
| NDI | An NDI source, written `MACHINE (Name)`; **Find** lists them, or press **NDI** in **Add channels** to add several with still pictures. Needs the NDI helper (see NDI below) |
| OMT | An Open Media Transport source, chosen from the list or typed as `host:port`; see OMT below |
| SRT | A stream that vMix or another sender sends to this server. **Find** lists what arrives, or press **SRT** in **Add channels** to see it with still pictures. Both also offer the free ports from 8891 to 8899: choose one, and the channel waits there and goes live when a sender comes. At the sender: type Caller, this server's address, a port from 8890 to 8899, no passphrase. Give each stream a port of its own, then its stream ID does not matter; on port 8890 the stream ID tells several streams apart. There is no password: a stream is only taken in when a channel has chosen it, but then from any sender that uses this port (on 8890: this port and stream ID). Where strangers can reach the server, use **Encoder sends here** or a long stream ID on port 8890 |
| TR-10 | JPEG XS, uncompressed, H.264 or H.265, with PCM or AES3 sound; choose a sender, paste its SDP, or connect it with an NMOS controller; see TR-10 below |
| Encoder sends here | The server receives: **Add channels → Channel for an encoder**. Its Edit dialog (and **Addresses**) shows where to send: RTMP server `rtmp://SERVER:1935/in` with the stream key (for OBS: Server and Stream Key), `srt://SERVER:8890?streamid=publish:in/KEY`, `rtsp://SERVER:8554/in/KEY`, or WebRTC/WHIP `http://SERVER:8080/in/KEY/whip`. The stream key is the password; **New stream key** replaces it and disconnects the old sender. Devices with only one address field take `rtmp://SERVER:1935/in/KEY`. RTMP, SRT and RTSP sending is not encrypted, so use it on your own network or a VPN |
| Other address | Streams the server fetches: `srt://`, `rtmp://`, `rtsp://`, `http(s)://` (HLS) |

| Output | Where |
| --- | --- |
| HLS, WebRTC, RTMP, SRT, RTSP | Switches on each channel; addresses under **Addresses** |
| Website and player page | See Website below |
| Multicast | RTP or plain UDP (MPEG-TS), announced with SAP; see Multicast below |
| AES67, NDI, OMT, TR-10 | See below |
| Send to another server | Edit → Add destination: `rtmp://`, `rtmps://`, `srt://`, `rtsp://`, or a decoder at `udp://address:port` (MPEG-TS) or `rtp://address:port` |

Raw pictures (NDI, OMT, JPEG XS, uncompressed) and everything browsers cannot play (MPEG-2, interlaced, VP8 from WebRTC) are converted to H.264; H.264 that browsers can play is passed through.

**Graphics chips:** Settings › "Video conversion runs on" chooses the processor or a graphics chip: NVIDIA (NVENC), Intel Quick Sync, or Intel/AMD through VA-API (`/dev/dri/renderD128`). With a chip, the whole conversion stays on it: decoding, deinterlacing, scaling and encoding, and only the preview picture every 2 s comes back to the processor. At start the server tries this with a short H.264 and a short MPEG-2 test clip per chip and logs `GPU chains: …`; a format the chip cannot decode is decoded by the processor as before. With VA-API the chip also converts the raw pictures of NDI and OMT; one such channel in 1080p60 still needs about 0.7 processor cores on an i3-7100U, against 0.2 for H.264 over SRT or RTMP, so prefer those when there are many. `install.sh` sets this up for Intel and AMD; with Docker use `docker-compose.gpu.yml` (Intel only). By hand: install the VA-API driver (`intel-media-va-driver-non-free` on Debian/Ubuntu, or `intel-media-va-driver`) and give the server's user access to `/dev/dri` (group `render`). Older Intel chips may offer only VA-API and not Quick Sync; the automatic choice then takes VA-API. Encoders such as OBS should send H.264 without B-frames (and with a keyframe every 2 s) so that a channel with WebRTC can be passed through instead of converted.

### Picture quality

**Edit → Several qualities in the player** adds a menu to the player, on the website, on the player page and in other websites: **Auto**, 1080p, 720p and 480p (only sizes below the channel's own). The browser remembers the choice.

- **Auto** follows the viewer's connection and does not load more than the player can show. It goes down within a few seconds when the connection is too slow, and up again when there is room. With WebRTC it can only find that out by trying, so it waits 20 seconds first, and longer after each try that failed.
- The server makes 720p (about 3.3 Mbit/s at 50 or 60 pictures a second, 2.2 at 25 or 30) and 480p (1.3 or 0.85 Mbit/s) all the time, whether somebody watches or not. That costs about as much again as converting the channel, so switch it on where it is needed.
- HLS and WebRTC only; all other outputs keep the full quality, and so does the HLS address for VLC and TVs. Devices that choose a quality by themselves can take `http://SERVER:8080/multi/CHANNEL/index.m3u8`.
- Channels that are watched through edge servers have no menu yet: edges fetch only the full quality.

### Buffers against an uneven connection

**Edit → Buffer** holds the stream back a little, so that short stops in the network do not show. The picture arrives that much later.

| Buffer | What it does | Usual |
|---|---|---|
| Input | Evens out what arrives, for all outputs at once. With SRT it is the latency: lost packets have that long to be sent again. The server holds SRT streams for up to another 0.4 s, against unevenness of the sender itself. | none (SRT: what the sender has set) |
| WebRTC | The browser keeps this much in reserve. | 0.2 s |
| HLS | How far the player stays behind, in browsers other than Safari. | 4 s |
| SRT output | The latency of SRT viewers. | what the player asks for |

- With SRT the larger of both sides' values counts, so a buffer here works without changing the sender. After a change the sender has to connect again, which takes a few seconds; other inputs start anew too.
- RTMP and RTSP viewers set a buffer in their own player (VLC: network caching). NDI, OMT, TR-10 and multicast have none of their own, only the input's. TR-10 outputs that read the channel's input directly go without that one too.
- A buffer bridges delays. Packets that are lost for good, as with UDP, it cannot bring back.
- The input buffer needs H.264 or H.265, which every channel has unless Video conversion is set to Never.

### Edge servers

Edges take viewers off the master. Install the server the same way on another machine and choose **Edge** on the first start. The edge lists the masters it finds on the local network; press **Connect to master**, or type the master's address. The master then shows a request with a six-digit code: press **Accept** only if the edge shows the same code. Both need the same version for this step; edges that are connected already stay connected through an update.

From then on the edge fetches each channel once from the master and serves viewers itself. The player page `/watch/<channel>` and the HLS address on the master send each new viewer to the least busy edge, and the player moves to another server when one fails. RTMP and SRT devices stay on the server they connect to, so give them an edge's address.

Under **Edges** on the master you can change the address viewers use to reach an edge, for example when it has a public name, or remove it.

Edges and master talk over HTTPS and RTSPS with their own certificates, so the connection is encrypted even across the internet. Compare the code when you accept an edge: somebody who intercepts the connection at that moment has another code on each side, and only one chance in a million for each attempt. Open the ports below on the master for edges that are not on the local network, and connect them with the typed address.

### Channels with login

Everyone who knows the address of a channel can watch it, unless you switch on **Edit → Only with login**. Then only the people under **Viewers** can: each has a name and a password.

- **In the browser** (website and player page) they sign in once; the browser remembers it.
- **VLC, TVs and screens** get an address of their own: **Addresses** on the channel, then choose the viewer. It contains that viewer's key, so whoever has it can watch. **New addresses** makes new ones, **New password** too; both disconnect whoever used the old ones, and removing a viewer does the same.
- A viewer may watch all channels with login.
- **Edges** check logins themselves. An edge with an older version, or one connected without HTTPS, does not get these channels; the list of edges says so.
- NDI, OMT, multicast, AES67 and TR-10 have no logins: if such an output is on, everybody on that network can receive the channel. HLS, WebRTC, RTMP, SRT and RTSP check the login but do not encrypt the picture. Over the internet use the HTTPS address, which covers the website, the player page and HLS.
- If you go back to a version from before December 30, 2026, these channels are open again: the older version does not know the switch.

### Viewers on the internet

- Enter the server's public name or IP address under **Settings → Public address**. WebRTC needs it when the server is behind a router. For an edge, its address for viewers is used.
- The server also answers over HTTPS on port 8443. Under **Settings → HTTPS certificate** upload a certificate for the server's name, for example `fullchain.pem` and `privkey.pem` from Let's Encrypt, and replace it before it expires. Without one, browsers warn.
- A page on HTTPS can only use edges that also have HTTPS: give each such edge a certificate (the same button on the edge's page) and an `https://` address for viewers on the master.

### Website

- **Website** in the administration opens the editor: title, introduction, footer, logo, layout (Theater: a large player with the channels below; Guide: the player with a channel list beside it; TV wall: all channels as pictures, the player opens on top), design (Dark, Light, Black) and an accent colour. Choose which channels appear, their order (drag them) and a short description. The preview on the right shows every change before it is saved, as on a computer or a phone.
- **Corner bug:** a small logo over the picture, in a corner you choose, with size and visibility. It uses the logo or its own picture (PNG with transparency). It appears on the website and on embedded players; VLC, RTMP, SRT and multicast get the picture without it. The player's own fullscreen button keeps it in view.
- Switch on **Published at the main address**: viewers then see the website at `http://server:8080/` (or the HTTPS address), and the administration is at `/admin/`. Until then the main address leads to the administration.
- **Embed** next to a channel copies the code for its player (`/watch/<id>`) on another website. The website itself can also be embedded.
- The website's player spreads viewers over the edges and moves to another one when an edge fails, like the player page.

### Multicast for VLC, decoders and audio networks

- The **Multicast** switch on a channel sends it on the local network as MPEG-TS over RTP (picture as it is streamed, AAC sound, the channel name as the service name); under **Edit → Multicast output → Format** it can be plain UDP instead, as the Polytron sends. Each channel gets its own group, starting at `239.255.20.1:5004`; another one can be set under **Edit → Advanced**.
- The server announces every multicast channel with SAP (RFC 2974) to `239.255.255.255:9875`. In VLC open **View → Playlist → Local Network → Network streams (SAP)**: the channels appear under the server's name. Decoders that read SAP list them the same way; others take the address from **Addresses** (`rtp://@239.255.20.1:5004`).
- **AES67 sound is optional** and off until **Settings → Offer AES67 sound** is switched on. Then each channel has an **AES67** switch: 48 kHz, 24 bit, stereo, 1 ms packets, groups from `239.255.30.1:5004`, announced with SAP. AES67 devices expect a PTP clock: keep the server's clock on the network's PTP grandmaster with linuxptp (`ptp4l` and `phc2sys`) and enter the grandmaster's ID and domain under **Settings → PTP clock**. Without PTP the sound still plays in VLC and most receivers, but drifts against PTP-locked devices.
- Choose the network port for multicast and how many routers it may cross (TTL, default 8) under **Settings**. On a server with several ports choose the port explicitly: "Automatic" follows the default route. Switches with IGMP snooping need an IGMP querier on the network, otherwise receivers miss the groups. Only the master sends multicast.

### NDI

- An NDI source can be a channel's input (see Inputs and outputs above): its picture is encoded to H.264 and its sound to AAC, so it plays everywhere. A channel cannot take its own NDI output as its input.
- The **NDI** switch on a channel offers it as an NDI source on the local network, named `SERVER (Channel name)`. NDI receivers such as NDI Studio Monitor, vMix or OBS list it. The picture goes out as full-resolution NDI (4:2:2, progressive; interlaced channels are deinterlaced), the sound as 48 kHz stereo. The source is always listed, but the server converts it only while a receiver is connected (the picture appears after 2 to 3 seconds) and stops 30 seconds after the last one left. A receiver then costs about 100 to 150 Mbit/s for 1080p, and the conversion up to one processor core per channel.
- NDI needs the small helper `ndi-bridge` (in `tools/ndi-bridge`) and the NDI runtime. Neither is in the Docker image or this repository: the NDI SDK has its own license and must be downloaded from [ndi.video](https://ndi.video/for-developers/ndi-sdk/) by whoever builds it. Without them the switch is greyed out and says why.
- To install on the server (Debian or Ubuntu):

  ```sh
  # Download the NDI SDK for Linux from ndi.video, run Install_NDI_SDK_v6_Linux.sh and accept the license.
  sudo apt install build-essential avahi-daemon libavahi-client3   # the NDI library finds sources with Avahi
  make -C tools/ndi-bridge NDI_SDK="$HOME/NDI SDK for Linux"
  sudo install tools/ndi-bridge/ndi-bridge /usr/local/bin/
  sudo install "$HOME/NDI SDK for Linux/lib/x86_64-linux-gnu/libndi.so.6" /usr/local/lib/ && sudo ldconfig
  ```

  Or leave the library where it is and start the server with `NDI_RUNTIME_DIR_V6="$HOME/NDI SDK for Linux/lib/x86_64-linux-gnu"`. `ndi-bridge check` prints the NDI version when everything is in place, and `ndi-bridge list` the sources it sees; the server checks the same at start (option `-ndi` for another path).
- License points of the NDI SDK (read the whole agreement in the SDK): keep the SDK up to date, mark NDI® as a trademark of Vizrt NDI AB, and do not pass SDK files on except those its documentation lists as redistributable. **A fixed-purpose appliance (a locked box, embedded Linux, a locked cloud image) needs a commercial license from NDI**; a normal Linux server that its owner can change is covered by the free SDK license.
- **NDI Discovery Server:** where NDI runs with a Discovery Server (NDI Access Manager › Advanced), enter its address in **Settings › NDI Discovery Server** (`10.1.1.10` or `10.1.1.10:5959`; several separated by commas). NDI inputs and **Find** then also list the sources registered there, and the server's NDI outputs are announced only there, not with mDNS. The server keeps its own NDI settings in `data/ndi/ndi-config.v1.json` (not `~/.ndi`) and restarts its NDI inputs and outputs when the setting changes. Port 5959 TCP to the Discovery Server must be open.
- For 1080p50/60 over NDI, give UDP a larger send buffer, otherwise Linux drops packets that NDI has to send again: `sudo sysctl -w net.core.wmem_default=1048576 net.core.wmem_max=8388608` (and the same two lines in `/etc/sysctl.d/90-ndi.conf` to keep them).
- NDI HX (compressed H.264/H.265 NDI) needs NDI's Advanced SDK and is not built.

### OMT

- The **OMT** switch on a channel offers it as an [Open Media Transport](https://openmediatransport.org) source on the local network, named `SERVER (Channel name)`, for vMix, OBS with the OMT plugin and others. Like NDI, it is converted only while somebody receives it. An OMT source can also be a channel's input, with 10 bit pictures when it has them.
- Sources are found with mDNS, or through OMT's discovery server when its address is entered in Settings › OMT; then only there. A source on another network can also be entered as `host:port`. The server's sources listen on TCP ports 6400 to 6600.
- The helper `omt-bridge` is this project's own program and contains `libvmx` (MIT license). `install.sh` and Docker build it; nothing has to be downloaded or accepted.

### TR-10: JPEG XS, uncompressed, H.264 and H.265, with NMOS

For professional AV-over-IP devices that follow the technical recommendations TR-10 of the [Video Services Forum](https://videoservicesforum.org/), which build on SMPTE ST 2110. Switch it on under **Settings → TR-10**. This software is not certified by anybody and claims no compatibility mark.

- **Sending:** under **Edit → TR-10 output** choose the picture (JPEG XS, Uncompressed, H.264 or H.265), its size and rate, and the sound. Each goes to a multicast group of its own, from `239.255.40.1:5004` (picture) and `239.255.50.1:5004` (sound). **Addresses** shows the description (SDP) for receivers without NMOS.
- **Receiving:** add a channel with the input type **TR-10**, then choose a sender from the list, paste an SDP, or connect it from an NMOS controller. The stream then goes out in every other format like any input.
- **NMOS:** the server is an NMOS node (IS-04 v1.3, IS-05 v1.1, IS-11 v1.0) on port 8060. It registers with a registry it finds by DNS or mDNS, or at the address you enter; without a registry controllers find it directly. **Without further settings NMOS has no password**: everyone who reaches port 8060 can see and connect the streams. Keep that port on the media network, or protect it as described next.
  - Picture, sound and ancillary data of a sender can be switched and moved one by one; the others go on without a break. Another format or other settings of the output start all of them anew, and so does switching one stream of a receiver.
- **Status monitoring** (AMWA BCP-008-01 and BCP-008-02 over IS-12, on port 8060 as well): controllers that know it see for every TR-10 input and output whether all is well, partly or not, separately for the network port, the stream, the PTP clock and the content, with the reason and with counters for lost and late packets. There is nothing to switch on.
  - A fault shows after 3 seconds, and it goes away when all was well for 3 seconds. The controller can change that time for each stream.
  - When a controller switches a sender and a receiver on at the same time, the receiver may count one interruption: the encoder needs some seconds. Connected to a sender that runs already it counts none.
- **Which sound goes where** (AMWA IS-08, on port 8060 as well): a received TR-10 stream can have up to 64 sound channels, a channel of this server has two. Normally the first two are used, and a single one goes to both sides. A controller can choose others, swap them or silence a side, and the same for the sound that is sent; you can do it under **Edit → Left sound / Right sound**, which appears when there is something to choose. Picture and sound go on meanwhile. Sound cannot be routed from one channel of this server to another. (Before, the channels of a stream with more than two were mixed together.)
- **Dolby and other undecoded sound** (AES3, VSF TR-10-12 and SMPTE ST 2110-31): **Edit → TR-10 output → Sound as AES3**, off by default. For receivers that decode Dolby Digital themselves, such as AV receivers. Good to know:
  - The sound goes out undecoded when the input has a Dolby Digital (AC-3) track with 48 kHz, taken from the programme's first one, also when another sound track comes before it. It works for inputs this server can read twice: UDP and RTP multicast, encoders that send here, and TR-10. Everything else, Dolby Digital Plus tracks included, goes out as decoded stereo inside AES3.
  - A received AES3 stream is recognised by its SDP. It may change between plain and undecoded sound at any time. Dolby Digital and Dolby Digital Plus are decoded for the other outputs; when the channel sends AES3 again, every kind passes unchanged. Kinds that cannot be decoded, such as Dolby E or DTS, are silent in the other outputs, and the channel says so.
  - A stream can have several pairs of channels. Normally the first pair is used; **Left sound / Right sound** chooses another one. Undecoded sound passes on to an AES3 output only when both sides come from the same pair, unswapped. When a stream returns from Dolby to plain sound, 0.2 s are silent, so that no remains of the undecoded sound can be heard as noise.
  - The user bits and the description (channel status) of the original are not kept; this server writes its own. The channels of an AES3 output cannot be swapped by a controller. Not tried with a device of another maker.
- **Subtitles and other ancillary data** (VSF TR-10-4, SMPTE ST 2110-40): a channel with a TR-10 input can hand it on to its TR-10 output. Switch on **Edit → Input → Pass on ancillary data**, off by default, and choose the sender's ancillary data in the list, paste its SDP, or connect it with a controller, which then sees a third sender and receiver for the channel. Good to know:
  - It goes out with the picture it came with, in a multicast group of its own (from `239.255.60.1:5004`), with the encryption and the error correction of the other streams. With another picture rate than the input's it goes with the nearest picture; for exact times leave **Size and rate** as it is.
  - The contents are not changed and not read: teletext, captions, time code and whatever else is in it. The other outputs (HLS, NDI, SRT and so on) cannot carry it, and it is not made from subtitles in other inputs. The line on which it was in the original picture is not kept.
  - The note about the shape of the picture (AFD) is left out when the output has another shape than the input, because it would be wrong.
  - When the ancillary data cannot be received, for example because it is not encrypted like the picture, picture and sound go on without it and the channel says so.
  - Not tried with a device of another maker.
- **NMOS over HTTPS and with sign-in** (AMWA BCP-003-01, IS-10, BCP-003-02): off by default, and only useful when the registry and the controllers of the network work this way too. Choose it under **Settings → TR-10 → NMOS connections**. It needs:
  - a name for this server in the DNS, such as `streamer.example.com`, and a certificate for that name with an **RSA key** of at least 2048 bits, uploaded under **Settings → HTTPS certificate** (with the certificates between it and the root);
  - the **root certificate** of the certificate authority that signs the network's devices. Only it is trusted, not the public ones;
  - for the sign-in, an authorization server that gives IS-10 tokens (signed with RS512), and a clock that is right (NTP). Enter its address, or publish it in the DNS as `_nmos-auth._tcp`.
  - Port 8060 then speaks HTTPS only. When the certificate is missing, does not fit or has expired, NMOS stops and the settings say why; it never goes back to plain HTTP. A renewed certificate is used at once. When the sign-in server is away, tokens are still checked with the keys it gave before, as long as this server runs.
  - With sign-in every request needs an access token that allows it, and is written to the server's log with the client and the user the token names (the user may be an e-mail address), but without the token.
  - This server signs in at the registry too, with a client ID and secret you enter, or it registers itself at the sign-in server and may have to be approved there. When that client was deleted there, use **Register again**. A secret goes only to the sign-in server it was entered for.
  - Registries found in the DNS must be announced with `api_proto=https`, and with `api_auth=true` when the sign-in is on.
  - Not possible: searching for senders in a registry that wants a user's sign-in (connect them with the controller, or paste the SDP), sign-in servers with `.local` names, and keys or tokens in other forms (`private_key_jwt`).
- **JPEG XS goes one way:** a server either sends or receives it, because both at once are too much for most machines. While a channel receives JPEG XS, none can send it, and the other way round. All other formats work in both directions at the same time.
- **Bandwidth of a 1080p60 picture:** JPEG XS at 4 bit per pixel about 510 Mbit/s, H.264 about 13 Mbit/s, uncompressed about 2.7 Gbit/s. A network port with 1 Gbit/s carries one JPEG XS picture, or 720p30 uncompressed. The interface refuses what does not fit. Use a wired network and switches with IGMP snooping and a querier.
- **PTP:** when the network has a PTP clock and the server's network port has a hardware clock, the streams follow it. `install.sh` sets up `ptp4l` for this as the service `polytron-ptp`; it only follows a clock and never offers one. Set the domain under **Settings → PTP domain** (127 as SMPTE ST 2059-2, AES67 devices and many clocks use 0); the line below it says whether a clock was found. Tested with a GPS clock. When the clock is gone for half a minute, and when it comes back, the streams stop for one or two seconds. Without a clock on the network the streams follow this machine, which the recommendations allow. In Docker the streams always follow this machine. AES67 sound uses the system clock and has its own setting, see above.
- **JPEG XS is covered by patents** (pool: Vectis IP); H.264 and H.265 have patent pools too. Whoever sells or operates a product with them has to clear that. `JXS=no sh install.sh` builds everything without JPEG XS. The library (SVT-JPEG-XS) is under the BSD-2-Clause-Patent license. JPEG XS needs an x86 processor.
- **HDR:** PQ, HLG and BT.2020 sources are sent and announced as they are, and received the same way. They are not converted to ordinary pictures (SDR), so they look pale in players that cannot show HDR.
- **Encryption** (Privacy Encryption Protocol, VSF TR-10-13): under **Settings → TR-10** make a key with **New key**, or enter the one of the other device, and choose it under **Edit → TR-10 output → Encryption**. Both devices need the same key with the same ID. A channel with **Receive encrypted streams** takes only encrypted ones; its other outputs, the website included, show the content without that protection. Only 128-bit keys are supported, and no key exchange over ECDH. Receivers go on by themselves when this server restarts; with Docker only if `docker-compose.yml` hands `/etc/machine-id` to the container (see the comment there), otherwise connect them again. The protocol does not notice a wrong key by itself: a coded picture then stays away with a message, uncompressed pictures and sound are noise. NMOS names the ID of a key, never the key.
- **Error correction** (VSF TR-10-6, draft of August 2023): **Edit → TR-10 output → Error correction**. A second stream, two ports above each, lets a receiver work out single packets the network lost; receivers that do not know it leave it out. Uncompressed video and large JPEG XS pictures (from 32 packets a millisecond, for example 1080p50 with 4 bits per pixel) need 6 % more bandwidth, and two lost packets in a row can be repaired. For everything slower the draft wants every packet twice, 0.1 ms apart. This server uses the correction of a received stream by itself when its SDP names it, and writes to the log when it repaired something. The delay grows by 12 ms at most, only where a packet is missing. Not tried with a device of another maker.
- **Two networks** (redundant streams after SMPTE ST 2022-7): choose a **Second network port** under **Settings → TR-10**. Every stream then goes out over both ports at the same time, over the second one to a group of its own (from `239.255.41.1:5004` for pictures, `239.255.51.1:5004` for sound and `239.255.61.1:5004` for ancillary data), and a stream that arrives over both is put together from the two. When a cable or a switch fails, the picture goes on without a gap, and the channel says that it has no protection now. Good to know:
  - Connect the second port to a second switch, with addresses of another subnet. Each network carries the full bit rate.
  - One network may be up to 10 ms behind the other. Receiving takes 12 ms longer with two ports.
  - NMOS and the PTP clock use the first port. While that network is down the streams go on, but no controller reaches the server.
  - Changing one of the two paths of a sender over NMOS leaves the other path alone. At a receiver it restarts the channel's input, so picture and sound stop for a moment.
  - When senders are in other subnets behind a router, Linux may refuse packets on the second port. Set `net.ipv4.conf.<port>.rp_filter=2` then.
- **Not supported:** content protection (HDCP; such streams are refused with a message), USB and serial data, InfoFrames, more than one picture and one sound stream per channel. H.265 encoded by an Intel or AMD chip carries no buffer timing data (HRD), because the driver does not write any.

### Without a Polytron

```sh
docker compose --profile test up --build
```

This also sends five test channels. Find them with `239.255.10.1-4:1234`. Run alone, `GROUP=224.2.2.1 sh tools/fake-polytron.sh` sends them the way a Polytron does: one multicast address, ports 1234, 1236, 1238 and 1240 (find them with `224.2.2.1:1234-1240`).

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
| 1935 TCP | RTMP, viewing and encoders sending |
| 8890 UDP | SRT, viewing and encoders sending |
| 8891 to 8899 UDP | SRT, one stream each that is sent to this server; a port that a UDP or RTP input uses is left out |
| 8554 TCP | RTSP, viewing (channels with RTSP on) and encoders sending |
| 9875 UDP out | SAP announcements to `239.255.255.255` |
| 5353 UDP, 5960 and up TCP | NDI: sources are announced with mDNS, each channel is sent from its own port |
| 8060 TCP | NMOS (only with TR-10 switched on) |
| 6400 to 6600 TCP | OMT sources |
| 319 and 320 UDP | PTP, multicast (only with TR-10 switched on and a network port with a clock) |
| 5004 and 5005 UDP | TR-10 pictures and sound, multicast in and out (`239.255.40.x`, `239.255.50.x`, with a second network port also `239.255.41.x` and `239.255.51.x`, or the groups set per channel) |
| 5004 UDP out | Multicast channels and AES67 (`239.255.20.x`, `239.255.30.x`, or the groups set per channel) |

## Develop

Go 1.24 or newer, no other Go packages. `ffmpeg`, `ffprobe` and `mediamtx` 1.23.0 must be installed. `sh tools/helpers.sh /usr/local/bin` builds the helpers for TR-10 and OMT (needs git, make, cmake, nasm, gcc, g++ and, for encryption, the headers of OpenSSL: `libssl-dev`).

```sh
go test ./...
go run . -mediamtx /path/to/mediamtx
sh tools/fake-polytron.sh      # test channels in a second terminal
```

Set `DEBUG=1` to log the complete output of a program that stopped.

## Running for years

The server looks after itself (`care.go`). Nothing has to be cleaned or restarted by hand:

- **Programs that stop** are started again within seconds. Programs that hang are noticed and restarted: FFmpeg after 15 seconds without a new picture, the NDI helper after 30 seconds, the streaming engine after about a minute and a half. When the graphics chip fails three times in a row, the processor converts for ten minutes; then the chip gets another try, and each pause after another failure is twice as long, up to a day.
- **The server itself** reports to systemd that it is alive. When it is stuck for 3 minutes, systemd starts it again. In Docker it ends itself and Docker starts it again.
- **Memory:** a program that uses three times its normal memory (and 256 MB more) is restarted. Installed with `install.sh`, all together may use at most 80 % of the machine's memory.
- **While nobody watches:** after 10 minutes the server clears its memory and what is left over (sessions, old pictures), and again every hour. After 30 minutes without viewers, a channel that has been running for a day gets a fresh start, one channel at a time; it is away for a few seconds. The streaming engine gets one every week, but only while no encoder is sending, because some encoders do not reconnect. Viewers of HLS, WebRTC, SRT, RTMP, RTSP and NDI, viewers on edges and destinations a channel is sent to all count as watching.
- **Multicast:** a server cannot know whether anybody watches multicast. A channel with multicast therefore gets its fresh start only once a week, between 3 and 5 at night by the server's clock (`timedatectl set-timezone Europe/Vienna` sets it).
- **Log:** a message that repeats is logged once an hour with the number of repeats. `install.sh` limits the system's log to 200 MB on disk and 50 MB in memory and three months (`/etc/systemd/journald.conf.d/polytron-webstreamer.conf`); with Docker the log takes at most 50 MB. Once a day the server logs its viewers, memory and open files.
- **Disk:** the still pictures, a new one every 2 seconds, are kept in memory, not on the disk. Streams are never written to the disk. The settings are stored twice (`config.json` and `config.json.bak`); when a disk error damages one, the server uses the other. The certificate the edges know has a second copy too.
- **New addresses:** when the router gives the machine another IP address, the server finds the network ports chosen in Settings again. An edge finds a master with a new address when both are on the same network and connected over HTTPS, which is the normal case (a master connected by name needs no search). The master sends viewers to an edge's new address, unless you entered an address for viewers yourself. Encoders, decoders and links keep the old address, so a fixed address for the server is still the better choice.
- **Clock:** when the clock is corrected by more than 10 seconds, for example after a start without network, all channels start again for a few seconds, because a stream cannot follow the step.
- **A disk that can no longer be written** does not stop the server: it goes on, starts again and follows new network addresses. Only changes in the settings are refused then.
- **The server itself** ends and starts again when it uses more than 1 GB of memory or nearly all connections it may have. One device cannot take the web interface away from the others by opening connections and leaving them.
- **A machine only for this server:** `sudo sh tools/unattended.sh on` also covers Linux itself. After a crash of the system the machine starts again after 10 seconds, the mainboard's watchdog resets it when everything hangs (from the next start on), and the system's log is kept on the disk, on DietPi too. `off` takes it back. Set the BIOS to "power on after a power failure" as well.
- **Browser pages** that stay open reconnect by themselves, also when a channel was switched off, or to another format, in between.
