#!/bin/sh
# Runs ptp4l for the network port the Polytron Webstreamer asks for. The server
# itself has no root rights, so its request is checked here: a port that has a
# clock, and a domain. This machine only ever follows a clock, it never offers one.
set -u
REQUEST=/var/lib/polytron-webstreamer/ptp-port
RUN=/run/polytron-ptp
now='' pid=''
trap '[ -z "$pid" ] || kill "$pid" 2>/dev/null; exit 0' TERM INT

read_request() {
	port='' domain=''
	[ -f "$REQUEST" ] && [ ! -L "$REQUEST" ] && read -r port domain _ <"$REQUEST"
	case "$port" in '' | *[!A-Za-z0-9_.-]* | .*) port='' ;; esac
	case "$domain" in '' | *[!0-9]* | ????*) port='' ;; esac
	[ -n "$port" ] && [ "$domain" -le 127 ] && ls -d "/sys/class/net/$port/device/ptp/"ptp* >/dev/null 2>&1 || port=''
}

while :; do
	read_request
	want=${port:+$port $domain}
	if [ "$want" != "$now" ] || { [ -n "$pid" ] && ! kill -0 "$pid" 2>/dev/null; }; then
		if [ -n "$pid" ]; then kill "$pid" 2>/dev/null; wait "$pid"; pid=''; fi
		now=$want
		rm -f $RUN/ptp4l $RUN/ptp4lro
		if [ -n "$want" ]; then
			# SMPTE ST 2059-2 with the longer interval for delay requests of
			# TR-10-1. A client uses the announce interval only to notice that its
			# master is gone; two seconds also suit clocks set up for AES67.
			cat >$RUN/ptp4l.conf <<-END
				[global]
				clientOnly 1
				domainNumber $domain
				logAnnounceInterval 1
				logSyncInterval -3
				logMinDelayReqInterval 2
				first_step_threshold 0.00002
				step_threshold 1.0
				time_stamping hardware
				network_transport UDPv4
				uds_address $RUN/ptp4l
				uds_ro_address $RUN/ptp4lro
				uds_ro_file_mode 0666
				summary_interval 10
				use_syslog 0
				verbose 1
				[$port]
			END
			/usr/sbin/ptp4l -f $RUN/ptp4l.conf &
			pid=$!
		fi
	fi
	sleep 5 & wait $!
done
