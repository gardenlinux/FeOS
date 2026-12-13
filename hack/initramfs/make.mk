# FeOS as the node's operating system (ADR 0009): feos-host-init as /init,
# feosd, and Firecracker and the guest where their packages put them.
#
# mkfs.xfs, which formats the node's empty local disks (ADR 0074), must be
# static, and none is built here yet: MKFS_XFS_STATIC=<path> puts one in
# as /usr/sbin/mkfs.xfs. Without it the node mounts the local disks that
# are FeOS's and leaves the empty ones.
MKFS_XFS_STATIC ?=

initramfs: target/firecracker/firecracker guest container-release
	mkdir -p target/rootfs/usr/sbin
	mkdir -p target/rootfs/etc/feos
	mkdir -p target/rootfs/usr/lib/feos/firecracker/$(FIRECRACKER_VERSION)
	mkdir -p target/rootfs/usr/lib/feos/guest/$(GUEST_VERSION)
	cp target/firecracker/firecracker target/firecracker/jailer target/rootfs/usr/lib/feos/firecracker/$(FIRECRACKER_VERSION)/
	cp target/guest/vmlinuz target/rootfs/usr/lib/feos/guest/$(GUEST_VERSION)/vmlinuz
	cp target/guest/initramfs.cpio target/rootfs/usr/lib/feos/guest/$(GUEST_VERSION)/initramfs
	cp target/guest/data.img.zst target/rootfs/usr/lib/feos/guest/$(GUEST_VERSION)/data.img.zst
	rm -f target/rootfs/bin/feos target/rootfs/bin/firecracker target/rootfs/bin/jailer
	rm -f target/rootfs/usr/share/feos/vmlinuz target/rootfs/usr/share/feos/initramfs
	cp target/container/x86_64-unknown-linux-musl/release/feos-host-init target/rootfs/usr/sbin/feos-host-init
	cp target/container/x86_64-unknown-linux-musl/release/feosd target/rootfs/usr/sbin/feosd
	cp target/container/x86_64-unknown-linux-musl/release/feos-authn target/rootfs/usr/sbin/feos-authn
	cp target/container/x86_64-unknown-linux-musl/release/diskd target/rootfs/usr/sbin/diskd
	rm -f target/rootfs/usr/sbin/mkfs.xfs
	if [ -n "$(MKFS_XFS_STATIC)" ]; then \
		file "$(MKFS_XFS_STATIC)" | grep -qE 'static(-pie)? linked' || \
			{ echo "$(MKFS_XFS_STATIC) is not statically linked"; exit 1; }; \
		cp "$(MKFS_XFS_STATIC)" target/rootfs/usr/sbin/mkfs.xfs; \
	fi
	sudo chown -R `whoami` target/rootfs/etc/feos/
	cd target/rootfs && rm -f init && ln -s usr/sbin/feos-host-init init
	docker run --rm -u $${UID} -v "`pwd`:/feos" feos-builder bash -c "cd hack/initramfs && ./mk-initramfs"

.PHONY: test-host
test-host: ## Boot the host kernel in QEMU: its kernel tests, then the node (after make kernel initramfs).
	hack/initramfs/test-host
