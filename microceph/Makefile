pkg_version=$(shell apt-cache policy ceph-common | awk '/Candidate:/{ print $$2 }' )
git_version=$(shell git describe --always --dirty --abbrev=10)
MC_VERSION=ceph-version: $(pkg_version); microceph-git: $(git_version)
LDFLAGS="-X 'github.com/canonical/microceph/microceph/version.version=$(MC_VERSION)'"

.PHONY: default
default: build

# Build targets.
.PHONY: build
build:
	go install -v -ldflags $(LDFLAGS) ./cmd/microceph
	go install -v -ldflags $(LDFLAGS) ./cmd/microcephd

# Testing targets.
.PHONY: check
check: check-static check-unit check-system

.PHONY: check-unit
check-unit:
	go test -cover -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out -o coverage.html

.PHONY: check-system
check-system:
	true

.PHONY: check-static
check-static:
ifeq ($(shell command -v golangci-lint 2> /dev/null),)
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
endif
ifeq ($(shell command -v shellcheck 2> /dev/null),)
	echo "Please install shellcheck"
	exit 1
endif
	golangci-lint run --timeout 5m

# Update targets.
.PHONY: update-gomod
update-gomod:
	go get -u ./...

	# Static pins
	go get github.com/canonical/lxd@stable-5.21 # Stay on v2 dqlite and LXD LTS client

	go mod tidy
	go get toolchain@none

# Update lxd-generate generated database helpers.
.PHONY: update-schema
update-schema:
	# Only the lxd-generate directives: the mockery ones load the package,
	# which does not compile until goimports below restores the imports.
	go generate -run mapper ./database/...
	gofmt -s -w ./database/
	goimports -w ./database/
	@echo "Code generation completed"

