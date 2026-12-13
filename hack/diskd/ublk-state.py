#!/usr/bin/env drgn
# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0
#
# The state of every ublk device of the running kernel, for a wedged
# recovery: per queue its daemon, its canceling flag and the requests
# waiting for their task work; per tag the io's flags and the block
# request's state and reference. Written against Linux 6.12's ublk_drv
# (struct ublk_rq_data with a kref, ubq->io_cmds); needs drgn and the
# kernel's debug info. Usage: sudo drgn hack/diskd/ublk-state.py
from drgn import Object, cast
from drgn.helpers.linux.idr import idr_for_each
from drgn.helpers.linux.llist import llist_for_each

IO_FLAGS = {0x01: "ACTIVE", 0x02: "OWNED_BY_SRV", 0x04: "ABORTED", 0x08: "NEED_GET_DATA", 0x80000000: "CANCELED"}
RQ_STATE = {0: "IDLE", 1: "IN_FLIGHT", 2: "COMPLETE"}
DEV_STATE = {0: "DEAD", 1: "LIVE", 2: "QUIESCED", 3: "FAIL_IO"}


def flags(v):
    return "|".join(n for b, n in IO_FLAGS.items() if v & b) or "0"


idr = prog["ublk_index_idr"]
for _, ptr in idr_for_each(idr.address_of_()):
    ub = cast("struct ublk_device *", ptr)
    info = ub.dev_info
    print(f"dev {int(info.dev_id)} state {DEV_STATE.get(int(info.state), int(info.state))} "
          f"flags {int(info.flags):#x} ub.state {int(ub.state):#x} "
          f"mutex owner {int(ub.mutex.owner.counter):#x} nr_queues_ready {int(ub.nr_queues_ready)}")
    for qid in range(int(info.nr_hw_queues)):
        ubq = cast("struct ublk_queue *", ub.__queues + qid * ub.queue_size)
        d = ubq.ubq_daemon
        dname = f"{int(d.pid)} {d.comm.string_().decode()} flags {int(d.flags):#x}" if d else "none"
        print(f" q{qid} daemon {dname} canceling {bool(ubq.canceling)} force_abort {bool(ubq.force_abort)} "
              f"nr_io_ready {int(ubq.nr_io_ready)}")
        waiting = []
        for node in llist_for_each(ubq.io_cmds.first):
            data = Object(prog, "struct ublk_rq_data", address=node.value_())
            rq = Object(prog, "struct request", address=data.address_ - prog.type("struct request").size)
            waiting.append(int(rq.tag))
        print(f"  io_cmds (dispatched, task work not run): {waiting}")
        tags = ub.tag_set.tags[qid]
        for tag in range(int(ubq.q_depth)):
            io = ubq.ios[tag]
            rq = tags.rqs[tag]
            line = f"  tag {tag:3d} io {flags(int(io.flags)):28s} res {int(io.res)}"
            if rq:
                data = Object(prog, "struct ublk_rq_data", address=rq.value_() + prog.type("struct request").size)
                st = int(rq.state)
                line += (f" rq tag {int(rq.tag)} {RQ_STATE.get(st, st)} op {int(rq.cmd_flags) & 0xff}"
                         f" ref {int(data.ref.refcount.refs.counter)}")
            # Only the interesting ones: started requests, or ios not armed.
            if (rq and int(rq.state) == 1) or not (int(io.flags) & 0x01):
                print(line)
