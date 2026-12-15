#!/bin/sh
# Removes any temporary "mgu-localsend" nftables rules from ip filter input & output.
TAG='"mgu-localsend"'
for chain in input output; do
    /usr/sbin/nft -a list chain ip filter "$chain" 2>/dev/null \
        | awk -v tag="$TAG" 'index($0, tag) > 0 { for (i=1; i<=NF; i++) if ($i == "handle") print $(i+1) }' \
        | while read -r h; do
            /usr/sbin/nft delete rule ip filter "$chain" handle "$h" 2>/dev/null || true
        done
done
exit 0
