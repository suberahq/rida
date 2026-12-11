# Contributing to Rida

Thank you for helping. Rida is early: the current work is the phase 0 spike, so
please open an issue to discuss a change before writing a large pull request.

## Developer Certificate of Origin

Rida uses the [Developer Certificate of Origin](https://developercertificate.org/)
(DCO), not a contributor licence agreement. By signing off a commit you certify
that you wrote it, or otherwise have the right to submit it under the project's
licence (Apache-2.0).

Sign off every commit with `-s`:

```sh
git commit -s -m "fix(grid): keep the header aligned while scrolling"
```

This adds a line with your real name and email:

```
Signed-off-by: Your Name <you@example.com>
```

To sign off commits you have already made on a branch:

```sh
git rebase --signoff main
```

Pull requests with unsigned commits cannot be merged.

## Development setup

You need Go (see `go.mod`), Node.js, Docker, GNU Make and the Wails v3 CLI at
the version pinned in `go.mod`. On Linux, also install the GTK 4 and WebKitGTK 6
development packages (`libgtk-4-dev libwebkitgtk-6.0-dev` on Debian and Ubuntu).
On Windows, run `make` from Git Bash or MSYS2.

```sh
make tools    # install the Wails CLI pinned in go.mod
make deps     # Go modules and frontend packages
make doctor   # check the toolchain
make db-up    # PostgreSQL with a one-million-row table
make dev      # run the app with live reload
```

`make` on its own lists every target. The Makefile calls the Wails Taskfiles
(`Taskfile.yml`, `build/*/Taskfile.yml`), which define the build flags and
packaging steps; change those there, not in the Makefile.

## Tests

```sh
make test     # unit tests
make test-pg  # all tests with the race detector, including PostgreSQL integration
make check    # gofmt, go vet, frontend type check and unit tests, as CI runs them
```

## Building and releasing

```sh
make build    # production binary in bin/
make run      # build, then run it
make package  # this OS: .dmg on macOS, AppImage/.deb/.rpm/Arch on Linux, NSIS installer on Windows
```

There are also targets for one format at a time: `package-dmg`,
`package-universal`, `package-linux`, `package-windows`, `package-msix`. To
package for another OS from your machine, run `make setup-cross` once; the
build then runs in Docker.

The version lives in `build/config.yml` (`info.version`). To cut a release:

1. Set the new version in `build/config.yml`, then in `build/darwin/Info.plist`,
   `build/windows/info.json`, `build/linux/nfpm/nfpm.yaml` and both files in
   `build/windows/msix/` (which take `<version>.0`). `make check-version`
   lists any file that still disagrees.
2. Commit the version and push it, and wait for CI to pass.
3. Tag it:

   ```sh
   make release-tag
   ```

   It checks the version, then tags the pushed HEAD `v<version>` and pushes
   the tag. The tag starts the **Release packages** workflow on GitHub,
   which checks the tag matches `build/config.yml`, builds the AppImage,
   `.deb`, `.rpm`, Arch package and Windows installer on an x86-64 runner
   and the universal `.dmg` on a Mac runner, and publishes the GitHub
   release `v<version>` with them and a `SHA256SUMS` file, under the names
   the website links to. Follow it with
   `gh run watch $(gh run list --workflow release.yml --event push --limit 1 --json databaseId --jq '.[0].databaseId')`.
   The `.app` in the `.dmg` is signed ad hoc, not with a Developer ID, so
   macOS asks people to allow it the first time they open it (see Getting
   started in the README).

   If the workflow fails, fix it and run it again from the Actions tab
   ("Re-run failed jobs"), or delete the tag (`git push origin :refs/tags/v<version>`
   and `git tag -d v<version>`), push the fix and tag again.

To try the packages before tagging, `make release-all` starts the same
workflow for the pushed HEAD without publishing, runs `make check` here
meanwhile, and fetches the packages into `bin/release/<version>/`. A commit
GitHub built already is not built again. `make publish` then publishes those
files as the release `v<version>` from your machine.

To build one OS's packages on that OS instead, run `make release`, or
`make release SIGN=1` (on macOS, `make release NOTARIZE=1`) to sign them;
set up signing credentials once with `wails3 setup`. The workflow does not
sign anything yet.

Signing happens before the packages are collected, so sign through
`make release` rather than afterwards. It signs the `.app` inside the macOS
`.dmg`, the Linux `.deb` and `.rpm` (not the AppImage) and the Windows
installer. The `rida.exe` inside the Windows installer is not signed yet:
the Wails installer task rebuilds the binary, which would drop a signature.

## Rules the code follows

- **The core never imports a database library.** Engine libraries are imported
  only inside their driver package under `internal/driver/`; a test enforces it.
- **Capabilities, never engine checks.** The UI and the core ask a driver what
  it supports; nothing outside a driver branches on the engine name.
- **Secrets only in the OS keychain.** Never write passwords or API keys to
  SQLite, config files or logs.
- **Never log** query text, query parameters, passwords or connection strings.
- **No telemetry**, and no network calls other than to the user's databases and
  their configured model endpoint.
- **No platform-specific code** outside small files named for their platform
  (`*_darwin.go`, `*_windows.go`, `*_linux.go`).

## Commit messages

Use [Conventional Commits](https://www.conventionalcommits.org/):
`feat(driver): …`, `fix(grid): …`, `docs: …`, `test: …`, `ci: …`.
