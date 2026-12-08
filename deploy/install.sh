#!/bin/sh
# Install or upgrade mqmetry as a systemd service (D4). Run as root on the
# target host, from the repository, after: CGO_ENABLED=0 go build -o mqmetry .
set -eu
cd "$(dirname "$0")/.."
test -x ./mqmetry || { echo "build first: CGO_ENABLED=0 go build -o mqmetry ." >&2; exit 1; }
id mqmetry >/dev/null 2>&1 || useradd --system --home-dir /var/lib/mqmetry --shell /usr/sbin/nologin mqmetry
install -m 0755 ./mqmetry /usr/local/bin/mqmetry
install -d -m 0750 -o root -g mqmetry /etc/mqmetry
if [ ! -e /etc/mqmetry/mqmetry.env ]; then
	install -m 0640 -o root -g mqmetry deploy/mqmetry.env.example /etc/mqmetry/mqmetry.env
	echo "edit /etc/mqmetry/mqmetry.env, then: systemctl restart mqmetry"
fi
install -m 0644 deploy/mqmetry.service /etc/systemd/system/mqmetry.service
install -d -m 0750 -o mqmetry -g mqmetry /var/lib/mqmetry
systemctl daemon-reload
systemctl enable mqmetry
systemctl restart mqmetry
systemctl --no-pager status mqmetry | head -5
