#!/bin/sh
# Wifi restart command for phev2mqtt that also reboots the Pi when the Wifi
# adapter itself has hung.
#
# Some USB Wifi adapters lock up (kernel log: "usb write fail, status: -71",
# "failed to power on mac") and then neither NetworkManager nor a driver reload
# can bring them back; only a power cycle does. This script does what the
# default restart does (disconnect, then reconnect to the car), then checks
# whether the adapter can still scan. If it can't scan for several attempts in
# a row, it reboots the Pi.
#
# Usage (as root): wifi-recover.sh <connection> [ifname]
#   connection:  the NetworkManager connection name (the car's SSID)
#   ifname:      Wifi interface (default wlan0)
#
# Settings (environment variables):
#   MAX_FAILURES   consecutive failed health checks before rebooting (default 5)
#   MIN_UPTIME     never reboot sooner than this many seconds after boot, so a
#                  Pi with a dead adapter doesn't reboot-loop (default 900)
#
# Use it as --wifi_restart_command, with --wifi_restart_time and
# --wifi_restart_retry_time set. Failures are counted once per call, so
# the reboot comes after about MAX_FAILURES * wifi_restart_retry_time.
# A car that is merely out of range does not count: the adapter can still
# scan, it just doesn't find the car.
set -u

CONN=${1:?usage: $0 <connection> [ifname]}
IFACE=${2:-wlan0}
MAX_FAILURES=${MAX_FAILURES:-5}
MIN_UPTIME=${MIN_UPTIME:-900}
STATE=${STATE_FILE:-/run/phev2mqtt-wifi-failures}

log() { echo "wifi-recover: $*"; }

# Normal restart: disconnect, then reconnect to the car.
nmcli device disconnect "$IFACE" || true
sleep 2
nmcli connection up "$CONN"
rc=$?

# Health check. A working adapter either scans fine or is merely busy; a
# hung one reports "Network is down" or "No such device".
healthy() {
	ip link show "$IFACE" >/dev/null 2>&1 || return 1
	out=$(iw dev "$IFACE" scan 2>&1)
	case $out in
	*"Network is down"* | *"No such device"*) return 1 ;;
	esac
	return 0
}

if healthy; then
	rm -f "$STATE"
	exit $rc
fi

failures=$(cat "$STATE" 2>/dev/null || echo 0)
failures=$((failures + 1))
echo "$failures" >"$STATE"
log "$IFACE can't scan (failure $failures of $MAX_FAILURES)"

if [ "$failures" -ge "$MAX_FAILURES" ]; then
	uptime_s=$(cut -d. -f1 /proc/uptime)
	if [ "$uptime_s" -lt "$MIN_UPTIME" ]; then
		log "not rebooting: up for only ${uptime_s}s (minimum ${MIN_UPTIME}s)"
	else
		log "adapter is hung; rebooting"
		rm -f "$STATE"
		systemctl reboot
	fi
fi
exit $rc
