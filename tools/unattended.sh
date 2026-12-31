#!/bin/sh
# For a machine that does nothing but run the Polytron Webstreamer and that
# nobody looks after: it starts again by itself when Linux hangs or crashes,
# and its log survives that. install.sh does not do this, because it concerns
# the whole machine:
#   sudo sh tools/unattended.sh on|off
set -eu
SYSCTL=/etc/sysctl.d/81-polytron-unattended.conf
MANAGER=/etc/systemd/system.conf.d/polytron-unattended.conf
AVAHI=/etc/systemd/system/avahi-daemon.service.d/polytron-unattended.conf
JOURNAL=/etc/systemd/system/polytron-journal.service
STORE=/var/lib/polytron-journal

[ "$(id -u)" = 0 ] || { echo "run it as root" >&2; exit 1; }
write() { mkdir -p "$(dirname "$1")"; cat >"$1.new"; sync "$1.new"; mv -f "$1.new" "$1"; }

case "${1:-}" in
on)
	# A kernel that crashed starts again after 10 seconds instead of standing still for ever.
	write $SYSCTL <<-'END'
		kernel.panic = 10
		kernel.panic_on_oops = 1
	END
	sysctl -q -p $SYSCTL
	# The mainboard's watchdog resets the machine when systemd does not answer
	# it any more. It is armed at the next start of the machine.
	if [ -e /dev/watchdog0 ]; then
		write $MANAGER <<-'END'
			[Manager]
			RuntimeWatchdogSec=60
		END
	else
		echo "This machine has no hardware watchdog."
	fi
	# NDI and OMT are found on the network through avahi, which Debian does not start again.
	write $AVAHI <<-'END'
		[Unit]
		StartLimitIntervalSec=0
		[Service]
		Restart=always
		RestartSec=5
	END
	# The system's log goes to the disk. DietPi keeps /var/log in memory and
	# empties all files in it every hour, but it does not follow a link.
	if [ "$(findmnt -n -o FSTYPE /var/log 2>/dev/null)" = tmpfs ]; then
		install -d -m 2755 -g systemd-journal $STORE
		write $JOURNAL <<-END
			# Installed by the Polytron Webstreamer's tools/unattended.sh
			[Unit]
			Description=The system's log on the disk
			DefaultDependencies=no
			RequiresMountsFor=/var/log $STORE
			After=systemd-remount-fs.service
			Before=systemd-journal-flush.service
			ConditionPathExists=!/var/log/journal

			[Service]
			Type=oneshot
			RemainAfterExit=yes
			ExecStart=/bin/ln -s $STORE /var/log/journal

			[Install]
			WantedBy=sysinit.target
		END
	else
		mkdir -p /var/log/journal
	fi
	systemctl daemon-reload
	if [ -e $JOURNAL ]; then systemctl enable --quiet polytron-journal; systemctl restart polytron-journal; fi
	journalctl --flush
	echo "On. The watchdog starts with the next start of the machine." ;;
off)
	if [ -e $JOURNAL ]; then
		systemctl disable --quiet --now polytron-journal
		journalctl --relinquish-var
		rm -f $JOURNAL
		if [ -L /var/log/journal ]; then rm -f /var/log/journal; fi
	fi
	rm -f $SYSCTL $MANAGER $AVAHI
	sysctl -q -w kernel.panic=0 kernel.panic_on_oops=0
	systemctl daemon-reload
	echo "Off. The old log is still in $STORE. The watchdog stops with the next start of the machine." ;;
*) echo "usage: sh tools/unattended.sh on|off" >&2; exit 2 ;;
esac
