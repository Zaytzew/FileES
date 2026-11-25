#!/bin/sh
# Prints "<sha256> <release> <file>" for the GUI and daemon in every Windows
# desktop bundle recorded in FILEES-BIN, including releases since removed from
# HEAD (read at the revision that added them). Read-only; streams each bundle
# and keeps only its SHA256SUMS.
#   sh tools/desktop-memory-analysis/release-hashes.sh [since-release] > <map.txt>
set -eu
repo=${FILEES_BIN_URL:-svn://cloud.atmprojekt.pl/FILEES-BIN}
since=${1:-r0}
since=${since#r}
svn log -v -q "$repo" |
  awk '/^r[0-9]+ \|/ { rev = substr($1, 2) }
       /A \/releases\/r[0-9]+[^\/]*\/desktop\/windows-amd64\/filees-client-windows-amd64\.tar\.gz/ {
         split($2, a, "/"); print a[3], rev }' |
  sort -u -k1,1 |
  while read -r release rev; do
    n=$(printf '%s' "$release" | sed 's/^r\([0-9]*\).*/\1/')
    [ "$n" -ge "$since" ] || continue
    svn cat "$repo/releases/$release/desktop/windows-amd64/filees-client-windows-amd64.tar.gz@$rev" |
      tar -xOzf - SHA256SUMS |
      awk -v r="$release" '/bin\/(filees|filees-gui-wails)\.exe$/ { f = $2; sub(/^\*?\.\/bin\//, "", f); print $1, r, f }'
  done
