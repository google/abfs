# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

SHELL := /bin/bash

include makefiles/checks.mk
include makefiles/version.mk
include makefiles/destdir.mk

VERSION_LDFLAGS := -X github.com/google/abfs/shared/version.version=$(VERSION) \
  -X github.com/google/abfs/shared/remote/servers/gcp.version=$(VERSION)

.PHONY: all all-non-abfs abfs cacheman cacheman-static ninjago abfsbox abfs-wrap-no-cgo tap-no-cgo ninjago-no-cgo abfsbox-no-cgo casfs-mounter casfuse-mounter install install-dispatcher abfs-server abfs-standalone maybe-copy-license abfs-bazel-daemon abfs-bazel-daemon-no-cgo install-hooks abfs-resources rbetap rbetap-no-cgo test-version

all: install-hooks abfs all-non-abfs abfs-server
	$(info )
ifneq ($(BINDIR), )
	$(info Installed versioned binaries in $(DESTDIR) and dispatcher in $(BINDIR)/abfs! Run 'abfs init' if this is your first time using abfs, otherwise run 'abfs cacheman restart'.)
else
	$(info Installed in $(DESTDIR)! Run 'abfs init' if this is your first time using abfs, otherwise run 'abfs cacheman restart'.)
endif

all-non-abfs: cacheman ninjago abfsbox abfs-wrap-no-cgo tap-no-cgo ninjago-no-cgo casfs-mounter casfuse-mounter abfsbox-no-cgo abfs-cmd-map-no-cgo abfs-bazel-daemon abfs-bazel-daemon-no-cgo abfs-resources rbetap-no-cgo

install-dispatcher:
ifneq ($(BINDIR), )
	mkdir -p $(BINDIR)
	sed -e "s|#LIB_PARENT_DIR#|$(LIB_PARENT_DIR)|g" scripts/abfs-dispatcher.sh > $(BINDIR)/abfs.tmp
	chmod 755 $(BINDIR)/abfs.tmp
	mv -f $(BINDIR)/abfs.tmp $(BINDIR)/abfs
	ln -sfn abfs $(BINDIR)/ninjago
	ln -sfn abfs $(BINDIR)/abfs-resources
endif
ifneq ($(BASH_COMPLETION_DIR), )
	mkdir -p $(BASH_COMPLETION_DIR)
	install -m 0644 scripts/abfs-bash-completion.sh $(BASH_COMPLETION_DIR)/abfs
endif

install-hooks:
	@# Use the common git dir, which also works in submodules and worktrees.
	@# Without .git here (e.g. a source tarball), there's nothing to do, even
	@# if a parent directory is a git repo.
	@set -e; \
	if [ ! -e .git ] || ! git_dir="$$(git rev-parse --git-common-dir 2>/dev/null)"; then \
		exit 0; \
	fi; \
	hooks_dir="$$git_dir/hooks"; \
	if [[ ! -f "$$hooks_dir/pre-commit" ]] || ! diff -q "$$hooks_dir/pre-commit" hooks/pre-commit; then \
		echo "Updating pre-commit hooks..."; \
		mkdir -p "$$hooks_dir"; \
		cp hooks/pre-commit "$$hooks_dir/."; \
		chmod +x "$$hooks_dir/pre-commit"; \
	fi

maybe-copy-license:
	@if command -v "cp" > /dev/null; then \
		cp LICENSE cmd/abfs/license/LICENSE; \
	fi

cacheman:
	go install -ldflags="$(VERSION_LDFLAGS)" ./shared/cacheman/cmd/cacheman

MUSL_CC ?= $(shell which musl-gcc 2>/dev/null || echo musl-gcc)

cacheman-static:
	@if ! command -v $(MUSL_CC) >/dev/null 2>&1; then 		echo "ERROR: $(MUSL_CC) not found. Please install musl-tools ('sudo apt install musl-tools') or specify MUSL_CC=/path/to/musl-gcc"; 		exit 1; 	fi
	CC=$(MUSL_CC) CGO_ENABLED=1 go build -ldflags="$(VERSION_LDFLAGS) -linkmode external -extldflags '-static' -s -w" 	  -o $(DESTDIR)/cacheman ./shared/cacheman/cmd/cacheman

# This is the multi-version friendly rule.
abfs: maybe-copy-license install-dispatcher
	go install -ldflags="$(VERSION_LDFLAGS)" ./cmd/abfs

# Standalone abfs binary installed directly into $(BINDIR), without the
# versioned abfs-<X.Y> layout or dispatcher script.
abfs-standalone: maybe-copy-license
	mkdir -p $(BINDIR)
	go build -ldflags="$(VERSION_LDFLAGS)" \
	  -o $(BINDIR)/abfs ./cmd/abfs

abfs-server: maybe-copy-license
	mkdir -p $(BINDIR)
	go build -ldflags="$(VERSION_LDFLAGS)" \
	  -o $(BINDIR)/abfs-server ./cmd/abfs-server

ninjago: install-dispatcher
#ninjago has its own version concept so we don't pass the VERSION_LDFLAGS
	go install -ldflags="-X github.com/google/abfs/shared/instance.forceFlavor=abfs.ninjago" \
	  ./cmd/ninjago

abfsbox:
	go build -ldflags="$(VERSION_LDFLAGS) -X github.com/google/abfs/shared/instance.forceFlavor=abfs.abfsbox" \
	  -o $(DESTDIR)/abfsbox ./cmd/abfsbox

abfs-bazel-daemon:
	go build -ldflags="$(VERSION_LDFLAGS) -X github.com/google/abfs/shared/instance.forceFlavor=abfs.bazel-daemon" \
	  -o $(DESTDIR)/abfs-bazel-daemon ./cmd/abfs-bazel-daemon

abfs-wrap-no-cgo:
	CGO_ENABLED=0 go build -ldflags="$(VERSION_LDFLAGS) -X github.com/google/abfs/shared/instance.forceFlavor=abfs.wrap" \
	  -o $(DESTDIR)/abfs-wrap-no-cgo ./cmd/abfs-wrap

tap-no-cgo:
	CGO_ENABLED=0 go build -ldflags="$(VERSION_LDFLAGS) -X github.com/google/abfs/shared/instance.forceFlavor=abfs.tap" \
	  -o $(DESTDIR)/tap-no-cgo ./cmd/tap

rbetap:
	go build -ldflags="$(VERSION_LDFLAGS) -X github.com/google/abfs/shared/instance.forceFlavor=abfs.rbetap" \
	  -o $(DESTDIR)/rbetap ./cmd/rbetap

rbetap-no-cgo:
	CGO_ENABLED=0 go build -ldflags="$(VERSION_LDFLAGS) -X github.com/google/abfs/shared/instance.forceFlavor=abfs.rbetap" \
	  -o $(DESTDIR)/rbetap-no-cgo ./cmd/rbetap

ninjago-no-cgo:
	CGO_ENABLED=0 go build -ldflags="-X github.com/google/abfs/shared/instance.forceFlavor=abfs.ninjago" \
	  -o $(DESTDIR)/ninjago-no-cgo ./cmd/ninjago

abfsbox-no-cgo:
	CGO_ENABLED=0 go build -ldflags="$(VERSION_LDFLAGS) -X github.com/google/abfs/shared/instance.forceFlavor=abfs.abfsbox" \
	  -o $(DESTDIR)/abfsbox-no-cgo ./cmd/abfsbox

abfs-cmd-map-no-cgo:
	CGO_ENABLED=0 go build -ldflags="$(VERSION_LDFLAGS) -X github.com/google/abfs/shared/instance.forceFlavor=abfs.cmd-map" \
	  -o $(DESTDIR)/abfs-cmd-map-no-cgo ./cmd/abfs-cmd-map

abfs-bazel-daemon-no-cgo:
	CGO_ENABLED=0 go build -ldflags="$(VERSION_LDFLAGS) -X github.com/google/abfs/shared/instance.forceFlavor=abfs.bazel-daemon" \
	  -o $(DESTDIR)/abfs-bazel-daemon-no-cgo ./cmd/abfs-bazel-daemon

# Set SKIP_SETCAP=1 to skip granting permissions for binaries (e.g. when building as part of a
# package).
# getcap and setcap are usually installed in /usr/sbin or /sbin, which aren't on
# a normal user's PATH on some distributions (e.g. Debian), so look there too.
GETCAP ?= $(shell PATH="$$PATH:/usr/sbin:/sbin" command -v getcap)
SETCAP ?= $(shell PATH="$$PATH:/usr/sbin:/sbin" command -v setcap)

# Fail if getcap or setcap is missing
define check-setcap
@if [[ -z "$(GETCAP)" || -z "$(SETCAP)" ]]; then \
	echo "ERROR: getcap/setcap not found in PATH, /usr/sbin or /sbin." >&2; \
	echo "They are needed to grant file capabilities to $@." >&2; \
	echo "Install them ('sudo apt install libcap2-bin' on Debian/Ubuntu) and run make again," >&2; \
	echo "or set SKIP_SETCAP=1 to skip granting capabilities." >&2; \
	exit 1; \
fi
endef

casfs-mounter:
	go install -ldflags="$(VERSION_LDFLAGS)" ./cmd/casfs-mounter
ifeq ($(SKIP_SETCAP), )
	$(check-setcap)
	@"$(GETCAP)" $(DESTDIR)/casfs-mounter | grep --quiet --ignore-case "cap_sys_admin=ep" || \
		(echo "casfs-mounter needs CAP_SYS_ADMIN permissions, so you might be asked for a sudo password here." && \
		sudo "$(SETCAP)" CAP_SYS_ADMIN,CAP_SYS_MODULE+ep $(DESTDIR)/casfs-mounter)
endif

casfuse-mounter:
	go install -ldflags="$(VERSION_LDFLAGS)" ./cmd/casfuse-mounter
ifeq ($(SKIP_SETCAP), )
	$(check-setcap)
	@"$(GETCAP)" $(DESTDIR)/casfuse-mounter | grep --quiet --ignore-case "cap_sys_resource=ep" || \
		(echo "casfuse-mounter needs CAP_SYS_RESOURCE permissions, so you might be asked for a sudo password here." && \
		sudo "$(SETCAP)" CAP_SYS_RESOURCE+ep $(DESTDIR)/casfuse-mounter)
endif

abfs-resources: install-dispatcher
	go install ./cmd/abfs-resources
ifeq ($(SKIP_SETCAP), )
	$(check-setcap)
	@"$(GETCAP)" $(DESTDIR)/abfs-resources | grep --quiet --ignore-case "cap_dac_override,cap_syslog=ep" || \
		(echo "abfs-resources needs CAP_DAC_OVERRIDE and CAP_SYSLOG permissions, so you might be asked for a sudo password here." && \
		sudo "$(SETCAP)" cap_dac_override,cap_syslog+ep $(DESTDIR)/abfs-resources)
endif

install: all

test-version:
	makefiles/tests/get_version_test.sh

clean:
	rm -f $(BINDIR)/abfs $(DESTDIR)/abfs $(BINDIR)/abfs-server $(DESTDIR)/abfs-server \
	$(DESTDIR)/cacheman $(BINDIR)/abfs-resources $(DESTDIR)/abfs-resources \
	$(DESTDIR)/casfs-mounter $(DESTDIR)/casfuse-mounter \
	$(DESTDIR)/tap-no-cgo \
	$(DESTDIR)/abfsbox $(DESTDIR)/abfsbox-no-cgo \
	$(BINDIR)/ninjago $(DESTDIR)/ninjago $(DESTDIR)/ninjago-no-cgo \
	$(DESTDIR)/abfs-wrap-no-cgo $(DESTDIR)/abfs-cmd-map-no-cgo \
	$(DESTDIR)/abfs-bazel-daemon $(DESTDIR)/abfs-bazel-daemon-no-cgo \
	$(DESTDIR)/rbetap $(DESTDIR)/rbetap-no-cgo
	rmdir --ignore-fail-on-non-empty $(DESTDIR) $(LIBDIR)/abfs-$(MAJOR_MINOR_VER) 2>/dev/null || true

# Optional targets kept in makefiles/*.google.mk (Debian packaging and release
# tooling). Included last so they never become the default goal.
-include $(wildcard makefiles/*.google.mk)
