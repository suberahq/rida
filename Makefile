# Rida: build, run and package locally.
#
# A thin front end over the Wails Taskfiles (Taskfile.yml, build/*/Taskfile.yml),
# which stay the source of truth for build flags and packaging. Run `make` for
# the list of targets. Works with GNU Make 3.81+ (macOS ships 3.81); on Windows
# run it from Git Bash or MSYS2.

APP      := rida
# The macOS bundle's name, which Finder and Spotlight show.
BUNDLE   := Rida
BIN      := bin
VERSION  = $(shell sed -n 's/^  version: "\(.*\)".*/\1/p' build/config.yml | head -n 1)
WAILS_VERSION = $(shell go list -m -f '{{.Version}}' github.com/wailsapp/wails/v3)
ARCH    ?= $(shell go env GOARCH)
RELEASE_DIR = $(BIN)/release/$(VERSION)

UNAME := $(shell uname -s)
ifeq ($(UNAME),Darwin)
  HOST_OS := darwin
else ifeq ($(UNAME),Linux)
  HOST_OS := linux
else
  HOST_OS := windows
endif
EXE := $(if $(filter windows,$(HOST_OS)),.exe,)

WAILS := wails3
TASK  := $(WAILS) task

# $(call yes,$(VAR)) is non-empty when VAR is 1, true or yes.
yes = $(filter 1 true yes,$(1))

.DEFAULT_GOAL := help

##@ Setup

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*## "} \
		/^##@/ {printf "\n\033[1m%s\033[0m\n", substr($$0, 5)} \
		/^[a-zA-Z0-9_-]+:.*## / {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)
	@echo
	@echo "Variables: ARCH=$(ARCH) VERSION=$(VERSION) (from build/config.yml)"

.PHONY: tools
tools: ## Install the Wails CLI at the version pinned in go.mod
	go install github.com/wailsapp/wails/v3/cmd/wails3@$(WAILS_VERSION)

.PHONY: deps
deps: ## Download Go modules and install frontend packages
	go mod download
	cd frontend && npm ci

.PHONY: doctor
doctor: ## Check that the toolchain is installed and at the right versions
	@ok=1; \
	for t in go node npm $(WAILS) docker; do \
		if command -v $$t >/dev/null 2>&1; then printf "  %-7s %s\n" $$t "$$(command -v $$t)"; \
		else printf "  %-7s MISSING\n" $$t; ok=0; fi; \
	done; \
	have=$$($(WAILS) version 2>&1 | head -n 1); \
	case "$$have" in *$(WAILS_VERSION)*) echo "  wails3 $$have (matches go.mod)";; \
		*) echo "  wails3 $$have, go.mod wants $(WAILS_VERSION): run make tools"; ok=0;; esac; \
	[ $$ok -eq 1 ]

.PHONY: rm-binary
# go build refuses to overwrite a file it cannot read as an object file, such as
# the universal binary package-universal leaves behind, so remove it first.
rm-binary:
	@rm -f $(BIN)/$(APP)$(EXE)

frontend/node_modules: frontend/package-lock.json
	cd frontend && npm ci
	@touch $@

##@ Develop

.PHONY: dev
dev: frontend/node_modules rm-binary ## Run the app with live reload
	$(TASK) dev

.PHONY: build
build: rm-binary ## Build a production binary for this machine into bin/
	$(WAILS) build

.PHONY: build-dev
build-dev: rm-binary ## Build a debug binary (no optimisations, keeps symbols)
	$(TASK) build DEV=true

.PHONY: run
run: build ## Build, then run the app
	$(TASK) run

.PHONY: bindings
bindings: ## Regenerate the TypeScript bindings in frontend/bindings
	$(TASK) common:generate:bindings

##@ Database

.PHONY: db-up
db-up: ## Start the local PostgreSQL (seeds one million rows on first start)
	docker compose up -d --wait

.PHONY: db-down
db-down: ## Stop the local PostgreSQL, keeping its data
	docker compose down

.PHONY: db-reset
db-reset: ## Delete the local PostgreSQL data and start it again
	docker compose down -v
	docker compose up -d --wait

.PHONY: db-mysql-up
db-mysql-up: ## Start the local MySQL (seeds a small shop on first start)
	docker compose --profile mysql up -d --wait mysql

.PHONY: db-mariadb-up
db-mariadb-up: ## Start the local MariaDB on port 3307 (seeds the same shop)
	docker compose --profile mariadb up -d --wait mariadb

.PHONY: db-clickhouse-up
db-clickhouse-up: ## Start the local ClickHouse (seeds a million events on first start)
	docker compose --profile clickhouse up -d --wait clickhouse

.PHONY: db-mssql-up
db-mssql-up: ## Start the local SQL Server (seeds a small shop on first start)
	docker compose --profile mssql up -d --wait mssql

.PHONY: db-mongo-up
db-mongo-up: ## Start the local MongoDB (seeds a shop on first start)
	docker compose --profile mongo up -d --wait mongo

.PHONY: db-redis-up
db-redis-up: ## Start the local Redis (seeds a shop's keys on first start)
	docker compose --profile redis up -d --wait redis
	docker compose --profile redis --profile redis-seed run --rm redis-seed

.PHONY: db-weaviate-up
db-weaviate-up: ## Start the local Weaviate (seeds authors and articles on first start)
	docker compose --profile weaviate up -d --wait weaviate
	docker compose --profile weaviate --profile weaviate-seed run --rm weaviate-seed

.PHONY: db-mssql
db-mssql: ## Open sqlcmd on the local SQL Server
	docker compose exec mssql /opt/mssql-tools18/bin/sqlcmd -C -S localhost -U rida -P rida -d rida

.PHONY: db-clickhouse
db-clickhouse: ## Open clickhouse-client on the local ClickHouse
	docker compose exec clickhouse clickhouse-client -u rida --password rida -d rida

.PHONY: db-mysql
db-mysql: ## Open the mysql client on the local MySQL
	docker compose exec mysql mysql -urida -prida rida

.PHONY: db-psql
db-psql: ## Open psql on the local database
	docker compose exec postgres psql -U rida -d rida

##@ Test

.PHONY: test
test: ## Run the Go unit tests
	go test ./...

.PHONY: test-pg
test-pg: db-up ## Run all Go tests with the race detector, including PostgreSQL integration
	RIDA_TEST_PG=1 go test -race -count=1 ./...

.PHONY: test-mysql
test-mysql: db-mysql-up ## Run the MySQL driver's tests against the local MySQL
	RIDA_TEST_MYSQL=1 go test -race -count=1 ./internal/driver/mysql/...

.PHONY: test-mariadb
test-mariadb: db-mariadb-up ## Run the MariaDB-specific driver tests against the local MariaDB
	RIDA_TEST_MARIADB=1 go test -race -count=1 -run Maria ./internal/driver/mysql/...

.PHONY: test-clickhouse
test-clickhouse: db-clickhouse-up ## Run the ClickHouse driver's tests against the local ClickHouse
	RIDA_TEST_CLICKHOUSE=1 go test -race -count=1 ./internal/driver/clickhouse/...

.PHONY: test-mssql
test-mssql: db-mssql-up ## Run the SQL Server driver's tests against the local SQL Server
	RIDA_TEST_MSSQL=1 go test -race -count=1 ./internal/driver/mssql/...

.PHONY: test-mongo
test-mongo: db-mongo-up ## Run the MongoDB driver's tests against the local MongoDB
	RIDA_TEST_MONGO=1 go test -race -count=1 ./internal/driver/mongo/...

.PHONY: test-redis
test-redis: db-redis-up ## Run the Redis driver's tests against the local Redis
	RIDA_TEST_REDIS=1 go test -race -count=1 ./internal/driver/redis/...

.PHONY: test-weaviate
test-weaviate: db-weaviate-up ## Run the Weaviate driver's tests against the local Weaviate
	RIDA_TEST_WEAVIATE=1 go test -race -count=1 ./internal/driver/weaviate/...

.PHONY: fmt
fmt: ## Format the Go code
	go fmt ./...

.PHONY: lint
lint: frontend/node_modules bindings ## Check formatting, go vet and the frontend types
	@files=$$(gofmt -l .); if [ -n "$$files" ]; then echo "gofmt needed:"; echo "$$files"; exit 1; fi
	go vet ./...
	cd frontend && npm run typecheck

.PHONY: check
check: lint test ## Everything CI checks, except the PostgreSQL tests (see test-pg)

.PHONY: bench
bench: db-up build ## Run the benchmark against the local database
	RIDA_BENCH=1 ./$(BIN)/$(APP)$(EXE)

##@ Package (for this machine unless noted)

.PHONY: package
package: package-$(HOST_OS) ## Package for this OS: .dmg, Linux packages or a Windows installer

.PHONY: package-darwin
package-darwin: package-dmg

.PHONY: package-app
package-app: rm-binary ## macOS: signed (ad hoc) .app bundle
	$(TASK) darwin:package

.PHONY: package-dmg
package-dmg: rm-binary ## macOS: .app in a styled .dmg
	rm -f $(BIN)/*.dmg
	$(TASK) darwin:package:dmg

.PHONY: package-universal
package-universal: ## macOS: universal (arm64 + amd64) .app in a .dmg
	rm -f $(BIN)/*.dmg
	$(TASK) darwin:package:universal
	$(if $(call yes,$(NOTARIZE)),$(MAKE) notarize-mac,$(if $(call yes,$(SIGN)),$(MAKE) sign-mac))
	$(TASK) darwin:create:dmg
	@# The .app and .dmg hold the universal binary; a stray copy in bin/ breaks the next go build.
	rm -f $(BIN)/$(APP)

.PHONY: package-linux
package-linux: ## Linux: AppImage, .deb, .rpm and Arch package (Docker on other hosts)
	$(TASK) linux:package

.PHONY: package-windows
package-windows: ## Windows: NSIS installer (set INSTALL_SCOPE=user for per-user)
	$(TASK) windows:package FORMAT=nsis $(if $(INSTALL_SCOPE),INSTALL_SCOPE=$(INSTALL_SCOPE))

.PHONY: package-msix
package-msix: ## Windows: MSIX package (run make msix-tools once first)
	$(TASK) windows:package FORMAT=msix

.PHONY: msix-tools
msix-tools: ## Windows: install the MSIX packaging tools
	$(TASK) install:msix:tools

.PHONY: setup-cross
setup-cross: ## Build the Docker image used to cross-compile for other OSes (~800 MB)
	$(TASK) setup:docker

##@ Sign (credentials from `wails3 setup`; make release does this with SIGN=1)

# These sign what is already in bin/ and never rebuild, so they can run between
# packaging and collecting a release.

.PHONY: sign-mac
sign-mac: ## macOS: sign bin/Rida.app with your Developer ID (before the .dmg is made)
	$(WAILS) tool sign --input "$(BIN)/$(BUNDLE).app"

.PHONY: notarize-mac
notarize-mac: ## macOS: sign and notarize bin/Rida.app (before the .dmg is made)
	$(WAILS) tool sign --input "$(BIN)/$(BUNDLE).app" --notarize

.PHONY: sign-linux
sign-linux: ## Linux: sign the .deb and .rpm in bin/ (PGP_KEY=path optional)
	@set -e; found=0; for f in $(BIN)/*.deb $(BIN)/*.rpm; do \
		[ -f "$$f" ] || continue; found=1; \
		echo "$(WAILS) tool sign --input $$f"; \
		$(WAILS) tool sign --input "$$f" $(if $(PGP_KEY),--pgp-key "$(PGP_KEY)"); \
	done; [ $$found -eq 1 ] || { echo "no .deb or .rpm in $(BIN)/; run make package-linux first"; exit 1; }

.PHONY: sign-windows
sign-windows: ## Windows: sign the installer in bin/ (SIGN_CERTIFICATE or SIGN_THUMBPRINT optional)
	$(WAILS) tool sign --input "$(BIN)/$(APP)-$(ARCH)-installer.exe" \
		$(if $(SIGN_CERTIFICATE),--certificate "$(SIGN_CERTIFICATE)") \
		$(if $(SIGN_THUMBPRINT),--thumbprint "$(SIGN_THUMBPRINT)") \
		$(if $(TIMESTAMP_SERVER),--timestamp "$(TIMESTAMP_SERVER)")

##@ Release

.PHONY: version
version: ## Print the app version
	@echo $(VERSION)

.PHONY: check-version
check-version: ## Fail unless every build file carries the version in build/config.yml
	@sh scripts/release.sh check-version "$(VERSION)"

.PHONY: release
release: ## Check, test, package and collect into bin/release/<version>/ (SIGN=1, or NOTARIZE=1 on macOS)
	$(MAKE) check-version
	$(MAKE) check
	rm -f $(BIN)/*.dmg $(BIN)/*.AppImage $(BIN)/*.deb $(BIN)/*.rpm $(BIN)/*.pkg.tar.zst $(BIN)/*-installer.exe $(BIN)/*.msix
	$(MAKE) release-$(HOST_OS)
	rm -rf "$(RELEASE_DIR)"
	@echo "Release $(VERSION):"
	@sh scripts/release.sh collect "$(VERSION)" $(HOST_OS) $(RELEASE_ARCH) $(BIN) "$(RELEASE_DIR)"

.PHONY: release-all
# Every package is built on GitHub (.github/workflows/release.yml): the
# Linux packages and the Windows installer on an x86-64 runner, as under
# emulation on Apple silicon the AppImage tooling does not run, and the .dmg
# on a Mac runner. HEAD must be pushed. The checks run here meanwhile.
release-all: ## Build every package on GitHub for the pushed HEAD, into bin/release/<version>/
	@sh scripts/release.sh check-version "$(VERSION)"
	@sh scripts/release.sh ci-start
	$(MAKE) check
	rm -rf "$(RELEASE_DIR)"
	@sh scripts/release.sh ci-fetch "$(RELEASE_DIR)"
	@sh scripts/release.sh check-release "$(VERSION)" "$(RELEASE_DIR)"

.PHONY: release-tag
# The workflow builds the tagged commit, checks the tag matches the version,
# and publishes the release with every package and SHA256SUMS.
release-tag: ## Tag the pushed HEAD v<version> and push it: GitHub builds and publishes the release
	@sh scripts/release.sh tag "$(VERSION)"

.PHONY: publish
publish: ## Publish bin/release/<version>/ as the GitHub release v<version>, at the pushed HEAD
	@sh scripts/release.sh publish "$(VERSION)" "$(RELEASE_DIR)"

# macOS releases are universal binaries; the others are for ARCH.
RELEASE_ARCH = $(if $(filter darwin,$(HOST_OS)),universal,$(ARCH))

.PHONY: release-darwin release-linux release-windows
release-darwin: package-universal

release-linux: package-linux
	$(if $(call yes,$(SIGN)),$(MAKE) sign-linux)

release-windows: package-windows
	$(if $(call yes,$(SIGN)),$(MAKE) sign-windows)

##@ Clean

.PHONY: clean
clean: ## Remove build output, packages and generated bindings
	rm -rf $(BIN) .task frontend/bindings build/linux/appimage/build
	find frontend/dist -mindepth 1 -maxdepth 1 ! -name .gitkeep -exec rm -rf {} +
