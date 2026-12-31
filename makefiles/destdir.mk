# Copyright 2023 Google LLC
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

# We want DESTDIR to be configurable.
ifeq ($(DESTDIR), )

# If it's not set, then we'll respect golang's behavior.
# Go installs will go into GOBIN if defined, otherwise GOPATH/bin.
# Strip any trailing /abfs-<ver>/bin in case GOBIN was exported by a parent make invocation.
DESTDIR := $(shell go env GOBIN | sed -E 's|/abfs-[^/]+/bin$$||')
ifeq ($(DESTDIR), )
DESTDIR := $(shell go env GOPATH)/bin
endif

endif #ifeq ($(DESTDIR), )

# BINDIR is where the top-level dispatcher (abfs and ninjago symlink) is installed.
# LIBDIR is the parent directory where versioned abfs-<major.minor>/bin directories live.
ifeq ($(LIBDIR), )
ifeq ($(BINDIR), )
BINDIR := $(DESTDIR)
endif
LIBDIR := $(BINDIR)
endif

ifeq ($(LIB_PARENT_DIR), )
LIB_PARENT_DIR := $(LIBDIR)
endif

override DESTDIR := $(LIBDIR)/abfs-$(MAJOR_MINOR_VER)/bin
override GOBIN := $(DESTDIR)
export GOBIN


