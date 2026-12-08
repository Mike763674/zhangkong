#!/bin/sh
# Installs or updates the palmdesk server. Run as root on the VPS after
# copying palmdesk-server and palmdesk.service (and optionally hosts, the
# host IDs allowed to register, and release.pub, the key that signs app
# updates) to /tmp/palmdesk-deploy/.
#
# The first time, say the address the server is reached at:
#     sh install-server.sh 203.0.113.7
# It is kept in /etc/palmdesk.env; later runs need no argument. A run that
# gives it changes only that line of the file: whatever else is there (a
# GOMEMLIMIT, see palmdesk.service) stays.
# Touches nothing but /opt/palmdesk, the palmdesk unit, that file, the state
# folder and the UFW rules for palmdesk's ports.
set -eu
SRC=/tmp/palmdesk-deploy
STATE=/var/lib/palmdesk
ENVF=/etc/palmdesk.env
UNIT=/etc/systemd/system/palmdesk.service

# A line of $ENVF that sets PUBLIC_IP (systemd allows blanks around the name).
IP_LINE='^[[:space:]]*PUBLIC_IP[[:space:]]*='
has_ip() { grep -q "$IP_LINE[[:space:]]*[^[:space:]]" "$ENVF" 2>/dev/null; }

PUBLIC_IP=${1:-${PUBLIC_IP:-}}
if [ -z "$PUBLIC_IP" ] && ! has_ip && [ -f "$UNIT" ]; then
    # An installation from when the address was written in the unit itself.
    PUBLIC_IP=$(sed -n 's/.*-public-ip \([0-9a-fA-F.:][0-9a-fA-F.:]*\).*/\1/p' "$UNIT" | head -n 1)
fi
if [ -n "$PUBLIC_IP" ]; then
    {
        # The other lines as they are (grep -v ends with 1 when there are
        # none; 2, an error, ends this script before $ENVF is replaced).
        if [ -f "$ENVF" ]; then grep -v "$IP_LINE" "$ENVF" || [ $? -eq 1 ]; fi
        echo "PUBLIC_IP=$PUBLIC_IP"
    } > "$ENVF.new"
    chmod 644 "$ENVF.new"
    mv -f "$ENVF.new" "$ENVF"
fi
if ! has_ip; then
    echo "the server's address is not known yet: sh install-server.sh ADDRESS" >&2
    exit 1
fi

install -d -m 755 /opt/palmdesk
install -m 755 "$SRC/palmdesk-server" /opt/palmdesk/palmdesk-server.new
mv -f /opt/palmdesk/palmdesk-server.new /opt/palmdesk/palmdesk-server
install -m 644 "$SRC/palmdesk.service" "$UNIT"

# hosts and release.pub go into the state folder, which systemd makes only
# when it first starts the service (DynamicUser= with StateDirectory=). On a
# first install they are put there after that start, and the server, which
# reads them only when it starts, is started once more.
STATE_FILES=
for f in hosts release.pub; do
    if [ -f "$SRC/$f" ]; then STATE_FILES="$STATE_FILES $f"; fi
done
install_state() {
    for f in $STATE_FILES; do
        install -m 644 "$SRC/$f" "$STATE/$f"
        echo "installed $STATE/$f"
    done
}
STATE_LATER=
if [ -d "$STATE" ]; then
    install_state
elif [ -n "$STATE_FILES" ]; then
    STATE_LATER=1
fi

ufw allow 3478/tcp comment 'palmdesk signaling + TURN over TCP' >/dev/null
ufw allow 3478/udp comment 'palmdesk STUN/TURN' >/dev/null
ufw allow 49160:49200/udp comment 'palmdesk TURN relay ports' >/dev/null

systemctl daemon-reload
systemctl enable palmdesk.service >/dev/null 2>&1
systemctl restart palmdesk.service
if [ -n "$STATE_LATER" ]; then
    # The first start makes the state folder; wait for it to have made its
    # files too: a server stopped while it writes its new certificate would
    # find half a file at every start after that. It makes turn.secret right
    # after the certificate (cmd/server/main.go).
    i=0
    while [ ! -f "$STATE/turn.secret" ] && [ "$i" -lt 10 ]; do
        sleep 1
        i=$((i + 1))
    done
    if [ ! -d "$STATE" ]; then
        echo "systemd made no $STATE:$STATE_FILES not installed; they are still in $SRC (see journalctl -u palmdesk)" >&2
        exit 1
    fi
    if [ ! -f "$STATE/turn.secret" ]; then
        echo "the server has not finished its first start (see journalctl -u palmdesk); installing$STATE_FILES all the same" >&2
    fi
    install_state
    systemctl restart palmdesk.service
fi
rm -rf "$SRC"
sleep 2
systemctl is-active palmdesk.service || true
