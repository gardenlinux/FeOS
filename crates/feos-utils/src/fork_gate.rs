// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//! Descriptors that no child may inherit, and the forks that would.
//!
//! A child gets a copy of every descriptor this process has open at its
//! fork (clone(2) without CLONE_FILES: fork, clone3, vfork, posix_spawn and
//! `std::process::Command::spawn` alike), and holds it until its exec closes
//! those marked close-on-exec, or until it closes them itself, which a
//! child that readies a jail first may do only after tens of milliseconds.
//! For most descriptors a copy held that long is harmless. For a TAP
//! device's it is not: a TAP device without IFF_MULTI_QUEUE has one queue,
//! which the descriptor holds attached until its last copy is closed, and
//! meanwhile every other attach fails with EBUSY, Firecracker's when it
//! builds the pod's network device, and the microVM does not boot.
//!
//! So a descriptor of that kind is opened, used and closed under
//! [`no_forks`], and every fork of this process happens under [`forking`]:
//! a child never has a copy of it. The fork alone needs the gate, not the
//! child's way to its exec, since the copies are made at the fork. Forks
//! pass the gate side by side; one holder of `no_forks` at a time keeps
//! the others and all forks out, which costs the TAP devices nothing: the
//! kernel takes their ioctls one at a time under the RTNL lock anyway.

use std::sync::{PoisonError, RwLock, RwLockReadGuard, RwLockWriteGuard};

static GATE: RwLock<()> = RwLock::new(());

/// Held while a descriptor is open that no child may inherit, such as a
/// TAP device's: no fork of this process begins until it is dropped.
/// Drop the descriptor before the guard.
pub fn no_forks() -> RwLockWriteGuard<'static, ()> {
    GATE.write().unwrap_or_else(PoisonError::into_inner)
}

/// Held across a fork of this process: none begins while a descriptor is
/// open under [`no_forks`].
pub fn forking() -> RwLockReadGuard<'static, ()> {
    GATE.read().unwrap_or_else(PoisonError::into_inner)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::{mpsc, Arc};
    use std::time::Duration;

    /// A fork waits for the descriptors kept from children, and they for
    /// a fork; forks pass side by side.
    #[test]
    fn a_fork_waits_for_what_no_child_may_inherit() {
        let one = forking();
        let two = forking();
        drop((one, two));

        let held = no_forks();
        let forked = Arc::new(AtomicBool::new(false));
        let (done, finished) = mpsc::channel();
        std::thread::spawn({
            let forked = forked.clone();
            move || {
                let _fork = forking();
                forked.store(true, Ordering::SeqCst);
                done.send(()).unwrap();
            }
        });
        assert!(
            finished.recv_timeout(Duration::from_millis(200)).is_err(),
            "a fork passed while a descriptor was kept from children"
        );
        assert!(!forked.load(Ordering::SeqCst));
        drop(held);
        finished.recv_timeout(Duration::from_secs(5)).unwrap();
        assert!(forked.load(Ordering::SeqCst));
    }
}
