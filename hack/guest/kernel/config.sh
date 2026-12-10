#!/bin/bash
# Guest kernel: Linux for FeOS in a Firecracker microVM.

export KERNEL_VERSION=7.3.8
export KERNEL_MAJOR=7.x
export KERNEL_SHA256=92e118f37ec9971bb20f91144cc5907fac4af7899f60109681ce2462e0e22eec
export KERNEL_CONFIG="feos-guest-linux-${KERNEL_VERSION}.config"

# The config starts from Firecracker's minimal microVM guest config of the
# Firecracker release in hack/firecracker/version; mk-config applies FeOS's
# changes on top and rebases it onto ${KERNEL_VERSION}.
export FC_GUEST_CONFIG_URL="https://raw.githubusercontent.com/firecracker-microvm/firecracker/v1.17.0/resources/guest_configs/microvm-kernel-ci-x86_64-6.1.config"

# The kernel's make, without a Rust toolchain. The guest kernel builds no
# Rust (CONFIG_RUST is off), yet Kconfig probes the rustc and bindgen it
# finds on PATH and writes their versions into the config, and IKCONFIG
# into the kernel: a host with another rustc first on PATH built another
# kernel, and each bump of rust-toolchain.toml left the committed config
# behind. Pointed at programs that cannot exist (/dev/null is no
# directory), the probes come out 0 on every host. Every make of the
# kernel tree goes through here, the build's too, whose syncconfig would
# probe again.
kernel_make() {
  make RUSTC=/dev/null/rustc BINDGEN=/dev/null/bindgen "$@"
}
