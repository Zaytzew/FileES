#!/bin/sh
# Build the Google Play bundle (AAB) of the Android companion.
#
# Same source, version and release key as the sideloaded channel APK, but the
# "play" build type has no APK self-update (Play forbids updating outside
# Play). Nothing here touches FILEES-BIN or channels/: the owner uploads the
# bundle in Play Console. Run on the Android build host after `svn update`
# and after regenerating app/libs/filees-androidbind.aar with 16 KB pages
# (android/README.md).
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
OUT="${OUT:-$root/dist/android-play}"

die() {
	echo "filees-build-android-play: $*" >&2
	exit 1
}

[ -d "$root/.svn" ] || die "source is not an SVN working copy: $root"
cd "$root"
[ -z "$(svn status -q)" ] || die "source WC has versioned changes"
[ -z "$(svn status -u -q | sed -n '/^[[:space:]]*\*/p')" ] || die "source WC is not at repository HEAD"
source_revision=$(svn info --show-item revision | tr -d '\r\n')
version="$(sed -n '1p' "$root/VERSION" | tr -d '\r\n').$source_revision"

cd "$root/android"
./gradlew --quiet clean bundlePlay
aab="$root/android/app/build/outputs/bundle/play/app-play.aab"
[ -f "$aab" ] || die "bundlePlay did not produce $aab"

manifest=$(find "$root/android/app/build/intermediates" -path '*play*' -name AndroidManifest.xml -path '*merged_manifest*' | head -n 1)
[ -n "$manifest" ] || die "merged play manifest not found"
! grep -q 'REQUEST_INSTALL_PACKAGES' "$manifest" || die "play manifest still requests package installs"
! grep -q 'UpdateInstallReceiver' "$manifest" || die "play manifest still has the self-update receiver"

sh "$root/tools/check-android-16k.sh" "$aab"

mkdir -p "$OUT"
target="$OUT/filees-mobile-$version-play.aab"
cp "$aab" "$target"
hash=$(sha256sum "$target" | awk '{print $1}')
echo
echo "Google Play bundle $target"
echo "versionCode $source_revision  sha256 $hash  size $(wc -c <"$target" | tr -d ' ')"
echo "upload it in Play Console; the same versionCode cannot be uploaded twice"
