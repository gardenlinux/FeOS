#!/bin/bash

export KERNEL_VERSION=6.12.63
export KERNEL_CONFIG="feos-linux-${KERNEL_VERSION}.config"

# The kernel's make, without a Rust toolchain: the host kernel builds no
# Rust either, and its config would otherwise carry the rustc versions of
# the build container's default toolchain (see hack/guest/kernel/config.sh).
kernel_make() {
  make RUSTC=/dev/null/rustc BINDGEN=/dev/null/bindgen "$@"
}
