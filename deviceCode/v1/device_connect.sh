#!/bin/bash
# Connect MC7700 via QMI AT!UDPID=68A2
set -e

DEVICE=/dev/cdc-wdm0
IFACE=wwan0
APN=OSC

# Wait up to 30s for the QMI device to appear (covers slow modem boot)
for i in $(seq 1 30); do
    [ -c "$DEVICE" ] && break
    sleep 1
done
[ -c "$DEVICE" ] || { echo "QMI device $DEVICE not found"; exit 1; }

# Wait for the network interface
for i in $(seq 1 15); do
    [ -d "/sys/class/net/$IFACE" ] && break
    sleep 1
done
[ -d "/sys/class/net/$IFACE" ] || { echo "Interface $IFACE not found"; exit 1; }

# Set raw IP mode
ip link set "$IFACE" down
echo Y > "/sys/class/net/$IFACE/qmi/raw_ip"
ip link set "$IFACE" up

# Start data session
qmicli -d "$DEVICE" \
       --device-open-net='net-raw-ip|net-no-qos-header' \
       --wds-start-network="apn=$APN,ip-type=4" \
       --client-no-release-cid

# DHCP
udhcpc -i "$IFACE" -q -t 5 -n