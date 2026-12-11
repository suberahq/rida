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
#       and collects them into /src/<out-dir>. The workflow
#       .github/workflows/release.yml runs it on an x86-64 runner, and
#       builds the .dmg on a Mac runner.
#   scripts/release.sh ci-start
#       Starts that workflow for the pushed HEAD, unless a run of it built
#       HEAD already.
#   scripts/release.sh ci-fetch <out-dir>
#       Waits for the workflow's run for HEAD, adds the packages it built
#       to <out-dir> and writes SHA256SUMS again.
#   scripts/release.sh check-release <version> <out-dir>
#       Fails unless <out-dir> holds every file the website links to.
#   scripts/release.sh publish <version> <out-dir>
#       Creates the GitHub release v<version> at the pushed HEAD, with the
#       files in <out-dir>, or replaces the files of one that exists.
#   scripts/release.sh tag <version>
#       Tags the pushed HEAD v<version> and pushes the tag. The workflow
#       then builds every package and publishes the release.
#   scripts/release.sh gather <from-dir> <out-dir>
#       Copies the packages of downloaded workflow artifacts, one folder
#       each, into <out-dir> and writes SHA256SUMS again.
#   scripts/release.sh publish-ci <version> <out-dir>
#       In the workflow, for a pushed tag v<version>: creates the GitHub
#       release at that tag with the files in <out-dir>, or replaces the
#       files of one that exists. Needs GH_TOKEN and GH_REPO.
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
	# rpm and Arch name the architecture as the kernel does.
	case "$arch" in
	amd64) karch=x86_64 ;;
	arm64) karch=aarch64 ;;
	*) karch=$arch ;;
	esac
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
		# wails3 tool package writes rida.deb and so on; name them by each
		# distro's convention, as the website links to them.
		*.deb) put "$f" "rida_${v}_$arch.deb" ;;
		*.rpm) put "$f" "rida-$v-1.$karch.rpm" ;;
		*.pkg.tar.zst) put "$f" "rida-$v-1-$karch.pkg.tar.zst" ;;
		*-installer.exe) put "$f" "rida-$v-windows-$arch-setup.exe" ;;
		*.msix) put "$f" "rida-$v-windows-$arch.msix" ;;
		esac
	done
	[ "$found" -eq 1 ] || die "no packages in $bin; run make package first"
	sums "$out"
}

# sums writes the SHA256SUMS of every file in a directory.
sums() {
	out=$1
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
	upload_release "$v" "$out" --target "$head"
}

# upload_release creates the release v<version> with the files in <out-dir>,
# or replaces the files of one that exists; the rest goes to gh release
# create.
upload_release() { # version, out-dir, gh release create flags...
	v=$1 out=$2 tag="v$1"
	shift 2
	files=$(for f in $(release_files "$v"); do printf '%s/%s ' "$out" "$f"; done)
	if gh release view "$tag" >/dev/null 2>&1; then
		echo "release $tag exists; replacing its files"
		# shellcheck disable=SC2086
		gh release upload "$tag" $files --clobber
	else
		# shellcheck disable=SC2086
		gh release create "$tag" $files "$@" --title "Rida $v" --generate-notes
	fi
	gh release view "$tag" --json url --jq .url
}

publish_ci() {
	v=$1 out=$2
	check_release "$v" "$out"
	command -v gh >/dev/null 2>&1 || die "publishing needs the GitHub CLI (gh)"
	[ -n "${GH_TOKEN:-}" ] || die "publish-ci runs in the workflow, with GH_TOKEN set"
	# The tag was pushed and starts the workflow, so it exists on GitHub.
	upload_release "$v" "$out" --verify-tag
}

tag_release() {
	v=$1 tag="v$1"
	check_version "$v"
	pushed
	if git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
		die "tag $tag exists here; set a new version in build/config.yml"
	fi
	if git ls-remote --exit-code --tags origin "refs/tags/$tag" >/dev/null 2>&1; then
		die "tag $tag exists on GitHub; set a new version in build/config.yml"
	fi
	git tag -a "$tag" -m "Rida $v"
	git push origin "refs/tags/$tag"
	echo "pushed $tag; GitHub builds and publishes the release:"
	echo "  gh run list --workflow $workflow --event push --limit 1"
}

# gather copies the files of the artifacts in from, one folder each with its
# own SHA256SUMS, into out, and writes one SHA256SUMS for them all.
gather() {
	from=$1 out=$2
	mkdir -p "$out"
	for f in $(find "$from" -type f ! -name SHA256SUMS); do
		name=$(basename "$f")
		cp "$f" "$out/$name"
		echo "  $out/$name"
	done
	sums "$out"
}

# The workflow that builds every package, and its artifacts: one per job.
workflow=release.yml
artifacts='rida-packages-*'

# pushed fails unless HEAD is committed and pushed, as GitHub builds and
# tags only commits it has.
pushed() {
	command -v gh >/dev/null 2>&1 || die "releasing needs the GitHub CLI (gh), signed in"
	[ -z "$(git status --porcelain)" ] || die "commit your changes first: GitHub builds the packages from a pushed commit"
	git fetch --quiet origin
	git merge-base --is-ancestor HEAD "origin/$(git rev-parse --abbrev-ref HEAD)" 2>/dev/null ||
		die "push HEAD first: GitHub builds the packages from a commit it has"
}

# runs lists the workflow's runs for a commit, newest first, as their ids;
# with a conclusion, only those that ended so.
runs() { # sha [conclusion]
	gh run list --workflow "$workflow" --event workflow_dispatch --limit 100 \
		--json databaseId,displayTitle,conclusion \
		--jq ".[] | select(.displayTitle == \"Release packages $1\") | select(\"${2:-}\" == \"\" or .conclusion == \"${2:-}\") | .databaseId"
}

ci_start() {
	pushed
	head=$(git rev-parse HEAD)
	if run=$(runs "$head" success | head -n 1) && [ -n "$run" ]; then
		echo "GitHub built the packages of $head already (run $run)"
		return
	fi
	before=$(runs "$head" | head -n 1)
	gh workflow run "$workflow" --ref "$(git rev-parse --abbrev-ref HEAD)" -f sha="$head" >/dev/null
	# The run shows up a moment after it is asked for.
	tries=0
	while run=$(runs "$head" | head -n 1) && [ "$run" = "$before" ]; do
		tries=$((tries + 1))
		[ "$tries" -le 30 ] || die "the run did not start; see gh run list --workflow $workflow"
		sleep 2
	done
	echo "GitHub is building the packages of $head (run $run)"
}

ci_fetch() {
	out=$1
	head=$(git rev-parse HEAD)
	run=$(runs "$head" success | head -n 1)
	if [ -z "$run" ]; then
		run=$(runs "$head" | head -n 1)
		[ -n "$run" ] || die "GitHub has not built $head; run scripts/release.sh ci-start"
		echo "waiting for GitHub to build the packages (run $run)"
		gh run watch "$run" --exit-status --compact --interval 20 >/dev/null ||
			die "building the packages failed; see gh run view $run --log-failed"
	fi
	tmp=$(mktemp -d)
	gh run download "$run" --pattern "$artifacts" --dir "$tmp" || { rm -rf "$tmp"; die "could not download the packages of run $run"; }
	gather "$tmp" "$out"
	rm -rf "$tmp"
}

cmd=${1:-}
[ $# -gt 0 ] && shift
case "$cmd" in
check-version) [ $# -eq 1 ] || die "usage: $0 check-version <version>"; check_version "$@" ;;
in-container) [ $# -eq 2 ] || die "usage: $0 in-container <version> <out-dir>"; in_container "$@" ;;
ci-start) [ $# -eq 0 ] || die "usage: $0 ci-start"; ci_start ;;
ci-fetch) [ $# -eq 1 ] || die "usage: $0 ci-fetch <out-dir>"; ci_fetch "$@" ;;
check-release) [ $# -eq 2 ] || die "usage: $0 check-release <version> <out-dir>"; check_release "$@" ;;
publish) [ $# -eq 2 ] || die "usage: $0 publish <version> <out-dir>"; publish "$@" ;;
publish-ci) [ $# -eq 2 ] || die "usage: $0 publish-ci <version> <out-dir>"; publish_ci "$@" ;;
tag) [ $# -eq 1 ] || die "usage: $0 tag <version>"; tag_release "$@" ;;
gather) [ $# -eq 2 ] || die "usage: $0 gather <from-dir> <out-dir>"; gather "$@" ;;
collect) [ $# -eq 5 ] || die "usage: $0 collect <version> <os> <arch> <bin-dir> <out-dir>"; collect "$@" ;;
*) die "usage: $0 check-version|collect|in-container|ci-start|ci-fetch|check-release|publish|publish-ci|tag|gather ..." ;;
esac
