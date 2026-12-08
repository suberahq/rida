#!/bin/sh
# Release helpers for the Makefile.
#
#   scripts/release.sh check-version <version>
#       Fails unless every file that embeds the app version agrees with it.
#   scripts/release.sh collect <version> <os> <arch> <bin-dir> <out-dir>
#       Copies the packages built in <bin-dir> to <out-dir> under versioned
#       names and writes SHA256SUMS.
set -eu

die() { echo "release: $*" >&2; exit 1; }

check_version() {
	v=$1
	[ -n "$v" ] || die "no version: set info.version in build/config.yml"
	bad=0
	expect() { # file, pattern that must match
		if ! grep -q -- "$2" "$1"; then
			echo "  $1: expected version $v" >&2
			bad=1
		fi
	}
	expect build/darwin/Info.plist "<string>$v</string>"
	expect build/windows/info.json "\"ProductVersion\": \"$v\""
	expect build/linux/nfpm/nfpm.yaml "^version: \"$v\""
	expect build/windows/msix/app_manifest.xml "Version=\"$v.0\""
	expect build/windows/msix/template.xml "Version=\"$v.0\""
	[ "$bad" -eq 0 ] || die "version mismatch with build/config.yml ($v); update the files above"
	echo "version $v: all build files agree"
}

collect() {
	v=$1 os=$2 arch=$3 bin=$4 out=$5
	mkdir -p "$out"
	found=0
	put() { # source, destination name
		cp "$1" "$out/$2"
		echo "  $out/$2"
		found=1
	}
	for f in "$bin"/*; do
		[ -f "$f" ] || continue
		name=$(basename "$f")
		case "$name" in
		*.dmg) put "$f" "rida-$v-macos-$arch.dmg" ;;
		*.AppImage) put "$f" "rida-$v-linux-$arch.AppImage" ;;
		# nfpm already names these by distro convention, version included.
		*.deb | *.rpm | *.pkg.tar.zst) put "$f" "$name" ;;
		*-installer.exe) put "$f" "rida-$v-windows-$arch-setup.exe" ;;
		*.msix) put "$f" "rida-$v-windows-$arch.msix" ;;
		esac
	done
	[ "$found" -eq 1 ] || die "no packages in $bin; run make package first"
	(
		cd "$out"
		rm -f SHA256SUMS
		files=$(ls | grep -v '^SHA256SUMS$')
		if command -v sha256sum >/dev/null 2>&1; then
			sha256sum $files >SHA256SUMS
		else
			shasum -a 256 $files >SHA256SUMS
		fi
	)
	echo "  $out/SHA256SUMS"
}

cmd=${1:-}
[ $# -gt 0 ] && shift
case "$cmd" in
check-version) [ $# -eq 1 ] || die "usage: $0 check-version <version>"; check_version "$@" ;;
collect) [ $# -eq 5 ] || die "usage: $0 collect <version> <os> <arch> <bin-dir> <out-dir>"; collect "$@" ;;
*) die "usage: $0 check-version|collect ..." ;;
esac
