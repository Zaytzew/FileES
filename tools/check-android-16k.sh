#!/bin/sh
# Refuse an APK or AAB whose 64-bit native libraries are not 16 KB aligned.
# Google Play rejects apps targeting Android 15+ whose arm64-v8a/x86_64
# libraries have a LOAD segment aligned below 16 KB; libgojni.so from gomobile
# needs -Wl,-z,max-page-size=16384 (android/README.md). 32-bit ABIs are exempt.
set -eu
archive=${1:?APK or AAB path required}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# Little-endian unsigned integer of $3 bytes at offset $2 in file $1.
le() {
  od -An -tu1 -j "$2" -N "$3" "$1" | awk '{for(i=1;i<=NF;i++) b[n++]=$i} END{v=0; for(i=n-1;i>=0;i--) v=v*256+b[i]; printf "%.0f\n", v}'
}

# unzip where present; python3's zipfile on hosts without it.
zip_list() {
  if command -v unzip >/dev/null 2>&1; then unzip -Z1 "$1"
  else python3 -c 'import sys,zipfile; print("\n".join(zipfile.ZipFile(sys.argv[1]).namelist()))' "$1"; fi
}
zip_read() {
  if command -v unzip >/dev/null 2>&1; then unzip -p "$1" "$2"
  else python3 -c 'import sys,zipfile; sys.stdout.buffer.write(zipfile.ZipFile(sys.argv[1]).read(sys.argv[2]))' "$1" "$2"; fi
}

# APK: lib/, AAB: base/lib/, gomobile AAR: jni/.
libs=$(zip_list "$archive" | grep -E '^((base/)?lib|jni)/(arm64-v8a|x86_64)/[^/]+\.so$' || true)
[ -n "$libs" ] || { echo "no 64-bit native libraries in $archive" >&2; exit 1; }
failed=0
for lib in $libs; do
  zip_read "$archive" "$lib" >"$work/lib.so"
  [ "$(le "$work/lib.so" 4 1)" = 2 ] || { echo "$lib: not a 64-bit ELF" >&2; failed=1; continue; }
  phoff=$(le "$work/lib.so" 32 8)
  phentsize=$(le "$work/lib.so" 54 2)
  phnum=$(le "$work/lib.so" 56 2)
  i=0; min=0
  while [ "$i" -lt "$phnum" ]; do
    entry=$((phoff + i * phentsize))
    if [ "$(le "$work/lib.so" "$entry" 4)" = 1 ]; then
      align=$(le "$work/lib.so" $((entry + 48)) 8)
      if [ "$min" = 0 ] || [ "$align" -lt "$min" ]; then min=$align; fi
    fi
    i=$((i + 1))
  done
  if [ "$min" -lt 16384 ]; then
    echo "$lib: LOAD segment alignment $min, Google Play requires 16384" >&2
    failed=1
  else
    printf '%s: 16 KB aligned\n' "$lib"
  fi
done
exit "$failed"
