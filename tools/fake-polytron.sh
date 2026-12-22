#!/bin/sh
# Sends test channels over multicast, like a Polytron would. Stop with Ctrl+C.
#   239.255.10.1:1234  MPEG-2 SD, interlaced 16:9, MP2 sound
#   239.255.10.2:1234  H.264 HD, interlaced, AC-3 sound
#   239.255.10.3:1234  H.264 720p, ready for browsers
#   239.255.10.4:1234  two MPEG-2 programs in one stream
# With GROUP set they all go to one group on ports 1234, 1236, 1238 and 1240,
# the way a Polytron sends: GROUP=224.2.2.1 sh tools/fake-polytron.sh
IF=${1:+&localaddr=$1}
dest() { if [ -n "$GROUP" ]; then echo "udp://$GROUP:$((1232 + 2 * $1))$OUT"; else echo "udp://239.255.10.$1:1234$OUT"; fi; }
OUT="?pkt_size=1316&ttl=1$IF"
pat() { echo "testsrc2=size=$1:rate=$2"; }
tone() { echo "sine=frequency=$1:sample_rate=48000"; }
trap 'kill 0' INT TERM EXIT
F="ffmpeg -v error -nostdin -re"
$F -f lavfi -i "$(pat 1024x576 50)" -re -f lavfi -i "$(tone 440)" \
  -vf "scale=720:576,setdar=16/9,interlace" -c:v mpeg2video -flags +ildct+ilme -alternate_scan 1 -b:v 4M -maxrate 5M -bufsize 2M -g 12 -bf 2 -c:a mp2 -b:a 192k \
  -metadata service_name="Test SD" -f mpegts "$(dest 1)" &
$F -f lavfi -i "$(pat 1920x1080 50)" -re -f lavfi -i "$(tone 550)" \
  -vf interlace -c:v libx264 -preset ultrafast -flags +ildct+ilme -b:v 8M -g 50 -c:a ac3 -b:a 192k \
  -metadata service_name="Test HD" -f mpegts "$(dest 2)" &
$F -f lavfi -i "$(pat 1280x720 25)" -re -f lavfi -i "$(tone 660)" \
  -c:v libx264 -preset ultrafast -pix_fmt yuv420p -bf 0 -b:v 3M -g 50 -c:a aac \
  -metadata service_name="Test 720p" -f mpegts "$(dest 3)" &
$F -f lavfi -i "$(pat 720x576 25)" -re -f lavfi -i "$(pat 720x576 25)" -re -f lavfi -i "$(tone 770)" \
  -map 0:v -map 2:a -map 1:v -map 2:a -c:v mpeg2video -b:v 3M -g 12 -c:a mp2 \
  -program title="Program A":st=0:st=1 -program title="Program B":st=2:st=3 -f mpegts "$(dest 4)" &
wait
