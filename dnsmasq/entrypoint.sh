#!/bin/sh
set -eu

: "${LAN_IF:?LAN_IF не задан в .env}"
: "${PORTAL_IP:=10.10.0.1}"
: "${PORTAL_HOST:=portal.lan}"
: "${DHCP_RANGE_START:=10.10.0.10}"
: "${DHCP_RANGE_END:=10.10.1.250}"
: "${DHCP_NETMASK:=255.255.254.0}"
: "${DHCP_LEASE:=1h}"
: "${DHCP_CAPPORT_URL:=}"
export LAN_IF PORTAL_IP PORTAL_HOST DHCP_RANGE_START DHCP_RANGE_END DHCP_NETMASK DHCP_LEASE

envsubst < /etc/dnsmasq.conf.template > /etc/dnsmasq.conf

if [ -n "$DHCP_CAPPORT_URL" ]; then
  # RFC 8910: URI Captive Portal API
  echo "dhcp-option=114,\"$DHCP_CAPPORT_URL\"" >> /etc/dnsmasq.conf
fi

mkdir -p /var/lib/misc
touch /var/lib/misc/dnsmasq.leases

echo "---- /etc/dnsmasq.conf ----"
cat /etc/dnsmasq.conf
exec dnsmasq --keep-in-foreground --conf-file=/etc/dnsmasq.conf
