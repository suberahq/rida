#!/bin/sh
# Release helpers for the Makefile.
#
#   scripts/release.sh check-version <version>
#       Fails unless every file that embeds the app version agrees with it.
#   scripts/release.sh collect <version> <os> <arch> <bin-dir> <out-dir>
#       Copies the packages built in <bin-dir> to <out-dir> under versioned
#       names and writes SHA256SUMS.
#   scripts/release.sh in-container <version> <out-dir>
#       Run in the image of build/docker/Dockerfile.release, with the repo
#       at /src: builds the Linux packages and the Windows installer from a
#       copy of the repo, so the host's node_modules and bin/ are left alone,
#       and collects them into /src/<out-dir>.
#   scripts/release.sh check-release <version> <out-dir>
#       Fails unless <out-dir> holds every file the website links to.
#   scripts/release.sh publish <version> <out-dir>
#       Creates the GitHub release v<version> at the pushed HEAD, with the
#       files in <out-dir>, or replaces the files of one that exists.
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

in_container() {
	v=$1 out=$2
	[ -d /src ] || die "in-container runs in the release image, with the repo at /src"
	rm -rf /build
	mkdir /build
	# The host's dependencies and output are for the host; build afresh.
	rsync -a --exclude node_modules --exclude /bin --exclude /.task --exclude /website \
		--exclude 'build/linux/appimage/build' --exclude '/cmd/app/*.syso' /src/ /build/
	cd /build
	(cd frontend && npm ci --no-audit --no-fund)
	wails3 task linux:package
	wails3 task windows:package FORMAT=nsis
	mkdir -p "/src/$out"
	collect "$v" linux amd64 bin "/src/$out"
	collect "$v" windows amd64 bin "/src/$out"
}

# The files the website links to (website/src/release.ts).
release_files() {
	v=$1
	echo "rida-$v-macos-universal.dmg"
	echo "rida-$v-windows-amd64-setup.exe"
	echo "rida-$v-linux-amd64.AppImage"
	echo "rida_${v}_amd64.deb"
	echo "rida-$v-1.x86_64.rpm"
	echo "rida-$v-1-x86_64.pkg.tar.zst"
	echo "SHA256SUMS"
}

check_release() {
	v=$1 out=$2
	missing=0
	for f in $(release_files "$v"); do
		if [ ! -s "$out/$f" ]; then
			echo "  missing $out/$f" >&2
			missing=1
		fi
	done
	[ "$missing" -eq 0 ] || die "the release is incomplete; run make release-all"
	(cd "$out" && if command -v sha256sum >/dev/null 2>&1; then sha256sum -c --quiet SHA256SUMS; else shasum -a 256 -c --quiet SHA256SUMS; fi) ||
		die "SHA256SUMS does not match the files in $out"
	echo "release $v: every file the website links to is in $out"
}

publish() {
	v=$1 out=$2 tag="v$1"
	check_release "$v" "$out"
	command -v gh >/dev/null 2>&1 || die "publishing needs the GitHub CLI (gh), signed in"
	[ -z "$(git status --porcelain)" ] || die "commit your changes first: the release is tagged at HEAD"
	head=$(git rev-parse HEAD)
	git fetch --quiet origin
	git merge-base --is-ancestor "$head" "origin/$(git rev-parse --abbrev-ref HEAD)" 2>/dev/null ||
		die "push HEAD first: GitHub tags the release at a commit it has"
	files=$(for f in $(release_files "$v"); do printf '%s/%s ' "$out" "$f"; done)
	if gh release view "$tag" >/dev/null 2>&1; then
		echo "release $tag exists; replacing its files"
		# shellcheck disable=SC2086
		gh release upload "$tag" $files --clobber
	else
		# shellcheck disable=SC2086
		gh release create "$tag" $files --target "$head" --title "Rida $v" --generate-notes
	fi
	gh release view "$tag" --json url --jq .url
}

cmd=${1:-}
[ $# -gt 0 ] && shift
case "$cmd" in
check-version) [ $# -eq 1 ] || die "usage: $0 check-version <version>"; check_version "$@" ;;
in-container) [ $# -eq 2 ] || die "usage: $0 in-container <version> <out-dir>"; in_container "$@" ;;
check-release) [ $# -eq 2 ] || die "usage: $0 check-release <version> <out-dir>"; check_release "$@" ;;
publish) [ $# -eq 2 ] || die "usage: $0 publish <version> <out-dir>"; publish "$@" ;;
collect) [ $# -eq 5 ] || die "usage: $0 collect <version> <os> <arch> <bin-dir> <out-dir>"; collect "$@" ;;
*) die "usage: $0 check-version|collect|in-container|check-release|publish ..." ;;
esac
