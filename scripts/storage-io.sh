#!/bin/bash
set -euo pipefail
storage=$(realpath -e "$1")
device=$(findmnt -n -o SOURCE --mountpoint "$storage")
[[ $device =~ ^/dev/loop[0-9]+$ ]]
[[ $(losetup -n -O BACK-FILE "$device") == "$storage.img" ]]
dio=/sys/block/${device##*/}/loop/dio
if [[ $(<"$dio") != 1 ]]; then
    sync -f "$storage"
    losetup --direct-io=on "$device"
    [[ $(<"$dio") == 1 ]]
fi
