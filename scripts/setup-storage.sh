#!/bin/bash
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."
[[ $EUID == 0 && -f config.toml && ! -L config.toml ]]
[[ $# == 0 || ( $# == 1 && $1 == --no-start ) ]]
[[ $PWD =~ ^/[a-zA-Z0-9_./-]+$ ]]
chown 10001:10001 config.toml
chmod 600 config.toml
limit=$(docker run --rm -v "$PWD/config.toml:/run/secrets/ghbackup.toml:ro" github-backup:local storage-limit)
[[ $limit =~ ^[0-9]+$ && $limit -ge 1073741824 ]]
[[ ! -L storage.img && ! -L storage ]]
mkdir -p storage
if [[ ! -e storage.img ]]; then
    [[ -z $(ls -A storage) ]]
    (set -C; : >storage.img)
    truncate -s "$limit" storage.img
    mkfs.ext4 -q -m 2 -F storage.img
fi
[[ -f storage.img && $(stat -c %s storage.img) == "$limit" ]]
unit=$(systemd-escape --path --suffix=mount "$PWD/storage")
units=/etc/systemd/system
cat >"$units/$unit" <<UNIT
[Mount]
What=$PWD/storage.img
Where=$PWD/storage
Type=ext4
Options=loop,discard,nodev,nosuid,noexec
[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable --now "$unit"
mountpoint -q storage
bash scripts/storage-io.sh storage
exec 9>storage/.setup.lock
flock -n 9
if [[ -d data ]]; then
    exec 8>>data/.controller.lock
    flock 8
fi
docker compose stop
for name in data restore; do
    dest=storage/$name
    [[ ! -L $dest ]]
    if [[ -L $name ]]; then
        [[ $(readlink -f "$name") == "$PWD/$dest" && -d $dest ]]
        continue
    fi
    if [[ -d $name ]]; then
        [[ ! -e $name.pre-storage && ! -e $dest ]]
        work=$(mktemp -d storage/.migrate-XXXXXXXX)
        cp -a "$name/." "$work/"
        diff -qr --no-dereference "$name" "$work"
        mv "$work" "$dest"
        mv "$name" "$name.pre-storage"
    fi
    mkdir -p "$dest"
    ln -s "$dest" "$name"
done
chown -R 10001:10001 storage/data storage/restore
exec 8>&-
docker compose run --rm --no-deps scheduler cleanup
sync -f storage
fstrim storage
cat >"$units/github-backup-compose.service" <<UNIT
[Unit]
Requires=docker.service
After=docker.service
RequiresMountsFor=$PWD/storage
[Service]
Type=oneshot
RemainAfterExit=yes
WorkingDirectory=$PWD
ExecStartPre=/bin/bash $PWD/scripts/storage-io.sh $PWD/storage
ExecStart=/usr/bin/docker compose up -d --no-build
ExecStop=/usr/bin/docker compose stop
TimeoutStartSec=180
[Install]
WantedBy=multi-user.target
UNIT
cat >"$units/github-backup-trim.service" <<UNIT
[Unit]
RequiresMountsFor=$PWD/storage
[Service]
Type=oneshot
ExecStart=/usr/sbin/fstrim $PWD/storage
UNIT
cat >"$units/github-backup-trim.timer" <<'UNIT'
[Timer]
OnBootSec=5min
OnUnitActiveSec=5min
AccuracySec=30s
[Install]
WantedBy=timers.target
UNIT
chmod 644 "$units/$unit" "$units/github-backup-"{compose.service,trim.timer,trim.service}
systemctl daemon-reload
systemctl enable --now github-backup-trim.timer
if [[ $# == 0 ]]; then
    systemctl enable github-backup-compose.service
    systemctl restart github-backup-compose.service
fi
