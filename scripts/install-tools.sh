#!/bin/sh
set -eu
arch=$(dpkg --print-architecture)
install_tool() {
    url=$(jq -er --arg a "$arch" --arg n "$1" '.[$a][$n].url' deploy/tools.lock.json)
    sha=$(jq -er --arg a "$arch" --arg n "$1" '.[$a][$n].sha256' deploy/tools.lock.json)
    curl -fsSL --retry 3 --max-time 180 "$url" -o /tmp/tool
    printf '%s  /tmp/tool\n' "$sha" | sha256sum -c -
    case "$1" in
        rclone) unzip -p /tmp/tool '*/rclone' > /out/rclone ;;
        git-lfs) tar -xzOf /tmp/tool --wildcards '*/git-lfs' > /out/git-lfs ;;
    esac
    chmod 755 "/out/$1"
    rm /tmp/tool
}
mkdir -p /out
install_tool rclone
install_tool git-lfs
