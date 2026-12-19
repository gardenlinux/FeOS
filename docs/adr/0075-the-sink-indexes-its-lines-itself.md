# ADR 0075: The sink indexes its lines itself, keeps its record in FeDB and the newest lines in memory

**Status:** Proposed · **Date:** 2026-12-19

`ferun-sink` becomes one Rust program that is the gate, the live tail,
the index and the store at once, without Kafka, Quickwit or a PostgreSQL
database of its own. It builds Tantivy indexes from the lines and spans
it takes and seals them every few seconds into splits: single objects in
the object store that a search opens with one ranged read. Its record is
kept in FeDB, an embedded database replicated among the sink's three
instances: streams, positions, quota, the catalogue of splits and the
instances' leases. Publishing a split and advancing the positions it
covers are one transaction. The newest lines of every stream stay in
memory, on the instance that took them and as a copy on a second one.
They serve follows, and the part of a search that no split holds yet. A
batch is answered once two instances on machines other than the sender's
hold it, so an acknowledged line is on two machines, as it is with Kafka.
The node still keeps what is not acknowledged in the guest's log, and
goes on from the positions the sink holds durably. This replaces ADR
0026's sections on Kafka and on Quickwit. Streams, labels, the gate, the
reads and their rules stay as ADR 0026 decides them.

## Context

- ADR 0026 put Kafka between the sink and Quickwit. Kafka answers a
  produce once two replicas have it, so an acknowledged line is on two
  machines at once. A read takes the lines Quickwit has not committed
  from the topic's tail, and a follow reads its object's partition. The
  day of replay guards an index that is lost. Of these, the follow and
  the tail are what a reader sees; Quickwit's own ingest would serve
  neither.
- Quickwit is a cluster of roles (indexers, searchers, a metastore, a
  control plane, a janitor) with its metastore in PostgreSQL. The sink
  uses a narrow part of it. Documents are only appended; reads filter by
  a few tags, a time range, a level and a trace ID, and look up whole
  words; retention drops whole splits. The core underneath is Tantivy, a
  library of the same authors.
- An installation of FeRun may be a few machines, and an operator may
  run many such installations from afar. Every program an installation
  runs is upgraded, watched and repaired in each of them. The log path
  alone is today the sink, its database, three Kafka brokers and
  Quickwit with a database of its own.
- FeDB, a separate project, is an embedded relational database for
  Rust, standalone or replicated by one Raft group of three voters. It
  has transactions over many rows, leases fenced by generations, jobs
  bound to the leader, change subscriptions and strong reads on a
  follower. It suits a record of small transactional writes. It does not
  suit lines, each of which would pass through consensus, the Raft log
  and the snapshots; ADR 0026 dropped the database as the hot stage for
  the same reason.
- The lines that matter most are a crashed pod's last ones.

## Decision

### One program, three instances

- `ferun-sink` is a Rust program; Tantivy and FeDB are libraries in it.
  An installation runs three instances on three machines, which are
  FeDB's voters. Each takes batches, keeps the newest lines, indexes and
  searches; the one on FeDB's leader also merges and expires splits. The
  instances share FeDB and the object store, and hand each other copies
  of batches.
- What the sink offers nodes, ingresses and readers stays ADR 0026's:
  OTLP's export, the positions, the reads, the follow and Jaeger's query
  API.

### A batch is answered once two machines hold it

- An instance that takes a batch checks it as the gate does (the peer,
  the labels, the quota, the offsets), puts it into its memory and hands
  it to one other instance on another machine, which puts it into its
  own. Then it answers. A node sends to an instance on a machine other
  than its own when it can choose, and the copy goes to a machine that
  is neither: where nodes and sink instances share machines, a lost
  machine is never both the sender and a holder.
- Every instance holds a lease in FeDB while it runs. The instance that
  took a batch indexes it. When that instance's lease expires, the
  instance holding the copies indexes those beyond their streams'
  durable positions. A split published under a lease that has passed is
  refused, so an instance that stalled and wakes up publishes nothing.
- A stream's position is a durable one: the offset its published splits
  reach. A node asks again after every lost connection to the sink and
  reads from there in the guest's log, which keeps what was not
  acknowledged, as today. Each (stream, offset) and each span ID is read
  once, as ADR 0026 has it.
- A line is lost only if the node and both instances holding it are lost
  before a split has it, or if the node never sent it. The latter is
  what a pod that dies with its node had not shipped, a fraction of a
  second as a rule.

### The newest lines in memory

- Each instance keeps per stream the newest lines it took or holds as a
  copy, bounded per stream and in all, for at least as long as a split
  takes to be published, plus the usual lag of indexing.
- They serve two reads: a follow, and the part of a search that no split
  holds yet. Both ask every instance and merge by (stream, offset). The
  follow keeps ADR 0026's rules: one object, a bounded rate, and the
  lines it skipped counted. A follow that resumes from an offset no
  longer in memory is told how many lines it missed.
- A line is readable once its batch is answered, and searchable once a
  split holds it.

### Splits in the object store, their record in FeDB

- Per index and partition, as ADR 0026 has them (an index per retention
  for lines and one for spans; lines partitioned by project, environment
  and object, spans by trace ID), an instance builds a Tantivy index from
  what it took. Every few seconds, or at a size, it seals the index into
  a split: one object in the object store whose footer opens it with one
  ranged read, as Quickwit's splits do.
- Publishing a split is one FeDB transaction under the instance's lease:
  the split's row (index, partition, time span, tags, size, object) and
  the positions of the streams it covers. Only then is a position
  answered as durable. No second mechanism makes a line indexed exactly
  once; the transaction does.
- FeDB keeps the rest of the sink's record too: the streams with their
  labels and time spans, the quota, and the ends of deleted streams.

### Merges, retention and deletes

- A job bound to FeDB's leader merges a partition's small splits of a
  time window into larger ones. It publishes the merged split and the
  retirement of its sources in one transaction. A retired split's object
  is deleted after a grace longer than any search runs.
- Retention retires the splits whose time span ends before their index's
  retention: whole splits, as with Quickwit.
- Deleting a project's environment or job ends its streams' rows at
  once, so no read finds their lines any more. A merge drops those lines
  when it rewrites a split that holds them.

### Searching

- An instance answers a search itself. It reads the catalogue with a
  strong read on its own FeDB replica, keeps the splits whose time span
  and tags match, reads the ranges it needs from the object store
  through a cache on its local disk, runs the query in Tantivy and adds
  the lines in the instances' memories. Words, regular expressions and
  filters keep ADR 0026's meaning.
- Tantivy's aggregations count what ADR 0021 counts from spans, an
  environment's traffic per service.

## Alternatives considered

- **Kafka and Quickwit**, as ADR 0026 decides. They stay in force until
  this is built. Replaced because Kafka is there for the follow and the
  tail, which memory serves, and Quickwit is a cluster of roles for a
  narrow use; together, three brokers in a JVM, Quickwit and a database
  for its metastore in every installation.
- **Valkey** for the newest lines: its streams have trimming, blocking
  reads and IDs to resume from, which fit. Not chosen: another program
  in every installation, whose persistence and cluster are not needed.
  The sink holds the lines anyway, and the one problem Valkey would
  solve, a follow arriving at an instance other than the stream's, is
  solved by asking all three.
- **Quickwit's ingest without Kafka**, the batch answered once Quickwit
  committed it: every stream waits a commit interval for each batch, and
  a node lost within it loses what was shipped and not committed.
- **Quickwit with its metastore on FeDB**: the metastore is a trait with
  a PostgreSQL and a file implementation, so a third is possible, but it
  keeps the cluster of roles and adds a fork to carry. **Quickwit's
  metastore as files in the object store** is meant for one writer.
- **Lines through FeDB**: every line through consensus, the Raft log,
  the store and the snapshots, at one leader's rate, delaying the record
  that needs it. ADR 0026 dropped the database's hot stage for the same
  reason.
- **A write-ahead log on the instance's local disk** in place of the
  copy: it survives a crash and a power loss, not a machine lost for
  good. ADR 0026 rejected a hot stage in memory per instance because the
  instances would have to share it. That objection does not hold here:
  the memory is not the store. The split is the store, the guest's log
  the buffer, and reads ask all three instances.
- **`feosd` writing to the object store and the memory itself**: the
  gate (a node writes only its pods' streams, a project's quota) would
  be bypassed, as ADR 0026 notes for Kafka, and a follow would have to
  reach the node, which opens no port.
- **The sink in Go beside FeDB as a service**: FeDB is embedded, and a
  bridge between Go and Rust would sit on every write.

## Consequences

- An installation's log path is three instances of one program and the
  object store: no JVM, no second database. In an installation of three
  machines they share the machines with `ferund` and the nodes.
- An acknowledged line is on two machines, as with Kafka. The split
  interval decides when a line is searchable, not whether it is kept.
- The sink is rewritten in Rust. Its API stays, so `ferund` and FeCode
  do not change. The node asks for positions again after a lost
  connection and prefers an instance on another machine.
- The split format, merges, the cache and the grace before deletion are
  code of our own where Quickwit spent years. Quickwit's split format,
  under Apache-2.0, is the model.
- The sink is FeDB's first application in FeRun. FeDB's backup and
  restore, the replacement of a voter and upgrades across versions
  become the sink's prerequisites. Whether `ferund` follows is not
  decided here.
- What a pod's program buffers before it writes to stdout is beyond the
  platform: a runtime that buffers a pipe, such as Python or the C
  library, loses its last lines in a crash whatever the sink does.

## Open questions

- The split interval and the number of partitions for an installation's
  size: how many splits a search of an environment over days reads,
  against how soon a line is searchable. To be measured before the
  values are fixed.
- How much memory the newest lines may take per instance, given an
  installation's volume and the lag of indexing.

## History

- 2026-12-19: proposed from a discussion of installations of a few
  machines run in numbers. Kafka was found to serve the follow and the
  tail, which the sink's memory can serve. The sink's own index on
  Tantivy and its record in FeDB take Quickwit's place, and a batch is
  answered once two machines hold it, so that losing Kafka does not
  weaken what an acknowledgement means.
