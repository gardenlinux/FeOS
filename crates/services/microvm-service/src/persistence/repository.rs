// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

use crate::persistence::{PersistenceError, VmRecord, VmStatus};
use feos_proto::microvm::{VmConfig, VmState};
use feos_utils::pod_id::PodId;
use log::{error, info};
use prost::Message;
use sqlx::encode::IsNull;
use sqlx::error::BoxDynError;
use sqlx::sqlite::{
    Sqlite, SqliteArgumentValue, SqliteConnectOptions, SqliteConnection, SqliteExecutor,
    SqliteJournalMode, SqlitePool, SqlitePoolOptions, SqliteTypeInfo, SqliteValueRef,
};
use sqlx::{Decode, Encode, Transaction, Type, TypeInfo, ValueRef};
use std::collections::HashSet;
use std::str::FromStr;
use std::time::{Duration, Instant};
use uuid::Uuid;

#[derive(Clone)]
pub struct VmRepository {
    pool: SqlitePool,
}

/// A VM's ID in the table: a UUID as its 16 bytes, a BLOB, as the VMs
/// made before short IDs have it, and a short ID as TEXT (ADR 0019).
#[derive(Debug, Clone, Copy)]
struct DbVmId(PodId);

impl Type<Sqlite> for DbVmId {
    fn type_info() -> SqliteTypeInfo {
        <Vec<u8> as Type<Sqlite>>::type_info()
    }

    fn compatible(ty: &SqliteTypeInfo) -> bool {
        <Vec<u8> as Type<Sqlite>>::compatible(ty) || <String as Type<Sqlite>>::compatible(ty)
    }
}

impl<'q> Encode<'q, Sqlite> for DbVmId {
    fn encode_by_ref(
        &self,
        args: &mut Vec<SqliteArgumentValue<'q>>,
    ) -> Result<IsNull, BoxDynError> {
        match self.0 {
            PodId::Uuid(id) => <Uuid as Encode<Sqlite>>::encode_by_ref(&id, args),
            id => <String as Encode<Sqlite>>::encode(id.to_string(), args),
        }
    }

    fn produces(&self) -> Option<SqliteTypeInfo> {
        Some(match self.0 {
            PodId::Uuid(_) => <Vec<u8> as Type<Sqlite>>::type_info(),
            _ => <String as Type<Sqlite>>::type_info(),
        })
    }
}

impl<'r> Decode<'r, Sqlite> for DbVmId {
    fn decode(value: SqliteValueRef<'r>) -> Result<Self, BoxDynError> {
        if value.type_info().name() == "BLOB" {
            let id = <Uuid as Decode<Sqlite>>::decode(value)?;
            return Ok(Self(PodId::Uuid(id)));
        }
        let id = <&str as Decode<Sqlite>>::decode(value)?;
        Ok(Self(PodId::parse(id)?))
    }
}

#[derive(sqlx::FromRow, Debug)]
struct DbVmRow {
    vm_id: DbVmId,
    image_uuid: Uuid,
    state: String,
    last_msg: String,
    pid: Option<i64>,
    config_blob: Vec<u8>,
}

fn string_to_vm_state(s: &str) -> Result<VmState, PersistenceError> {
    match s {
        "VM_STATE_CREATING" => Ok(VmState::Creating),
        "VM_STATE_CREATED" => Ok(VmState::Created),
        "VM_STATE_RUNNING" => Ok(VmState::Running),
        "VM_STATE_PAUSED" => Ok(VmState::Paused),
        "VM_STATE_STOPPED" => Ok(VmState::Stopped),
        "VM_STATE_CRASHED" => Ok(VmState::Crashed),
        "VM_STATE_SUSPENDED" => Ok(VmState::Suspended),
        "VM_STATE_UNSPECIFIED" => Ok(VmState::Unspecified),
        _ => Err(PersistenceError::InvalidStateString(s.to_string())),
    }
}

impl VmRepository {
    /// Opens the database in WAL mode, which it keeps: a write syncs the
    /// log once, where the rollback journal syncs the journal, its
    /// directory and the database, and is as durable. A commit waits for
    /// that sync (`synchronous=FULL`, SQLite's default), ~5 ms on a node's
    /// disk and tens of ms when it writes back much else: the dispatcher
    /// keeps the changes that come at once in one commit ([`Batch`]).
    pub async fn connect(db_url: &str) -> Result<Self, PersistenceError> {
        let options = SqliteConnectOptions::from_str(db_url)?.journal_mode(SqliteJournalMode::Wal);
        let pool = SqlitePoolOptions::new()
            .max_connections(1)
            .connect_with(options)
            .await?;

        info!("Persistence: Running database migrations...");
        sqlx::migrate!("./migrations").run(&pool).await?;
        info!("Persistence: Database migrations completed.");

        Ok(Self { pool })
    }

    /// Begins a batch of reads and changes, kept by one commit. It holds
    /// the one connection until it is committed: nothing else reads or
    /// writes meanwhile.
    pub async fn begin(&self) -> Batch {
        Batch {
            tx: self.pool.begin().await.map_err(|e| e.to_string()),
            written: HashSet::new(),
            wrote: false,
            then: Vec::new(),
        }
    }

    pub async fn get_vm(&self, vm_id: PodId) -> Result<Option<VmRecord>, PersistenceError> {
        get_vm(&self.pool, vm_id).await
    }

    pub async fn list_all_vms(&self) -> Result<Vec<VmRecord>, PersistenceError> {
        list_all_vms(&self.pool).await
    }

    pub async fn save_vm(&self, vm: &VmRecord) -> Result<(), PersistenceError> {
        save_vm(&self.pool, vm).await
    }

    pub async fn update_vm(
        &self,
        vm_id: PodId,
        status: Option<(VmState, &str)>,
        pid: Option<i64>,
    ) -> Result<bool, PersistenceError> {
        update_vm(&self.pool, vm_id, status, pid).await
    }

    pub async fn delete_vm(&self, vm_id: PodId) -> Result<(), PersistenceError> {
        delete_vm(&self.pool, vm_id).await
    }
}

/// What a batch does once its changes are kept, or with why they are not.
type Then = Box<dyn FnOnce(Result<(), PersistenceError>) + Send>;

/// Reads and changes of the records in one transaction, committed once: a
/// group commit, one sync of the log for all its changes. What depends on
/// a change, an answer, a worker, an event sent on, is done once it is
/// kept ([`Batch::then_for`]), in the order it was asked for.
pub struct Batch {
    tx: Result<Transaction<'static, Sqlite>, String>,
    /// The VMs whose records were changed: what rests on one of them waits
    /// for the commit.
    written: HashSet<PodId>,
    /// Whether any record was changed: what rests on all of them waits
    /// for the commit.
    wrote: bool,
    then: Vec<Then>,
}

impl Batch {
    fn tx(&mut self) -> Result<&mut SqliteConnection, PersistenceError> {
        match &mut self.tx {
            Ok(tx) => Ok(&mut **tx),
            Err(e) => Err(PersistenceError::NotKept(format!("no transaction: {e}"))),
        }
    }

    /// Reads the record as the batch has it, its changes so far too.
    pub async fn get_vm(&mut self, vm_id: PodId) -> Result<Option<VmRecord>, PersistenceError> {
        get_vm(self.tx()?, vm_id).await
    }

    pub async fn list_all_vms(&mut self) -> Result<Vec<VmRecord>, PersistenceError> {
        list_all_vms(self.tx()?).await
    }

    pub async fn save_vm(&mut self, vm: &VmRecord) -> Result<(), PersistenceError> {
        self.write(vm.vm_id);
        save_vm(self.tx()?, vm).await
    }

    /// Sets the VM's state and why, and its VMM's pid, those given, in one
    /// write; false without the record.
    pub async fn update_vm(
        &mut self,
        vm_id: PodId,
        status: Option<(VmState, &str)>,
        pid: Option<i64>,
    ) -> Result<bool, PersistenceError> {
        self.write(vm_id);
        update_vm(self.tx()?, vm_id, status, pid).await
    }

    pub async fn delete_vm(&mut self, vm_id: PodId) -> Result<(), PersistenceError> {
        self.write(vm_id);
        delete_vm(self.tx()?, vm_id).await
    }

    fn write(&mut self, vm_id: PodId) {
        self.written.insert(vm_id);
        self.wrote = true;
    }

    /// Runs `then`, which rests on the record of `vm_id`, or on every
    /// record with None, once what the batch changed of it is kept, with
    /// an error if it is not: at once if it changed nothing of it, else
    /// after the commit, after what was asked for before it. What rests on
    /// a record keeps its order: once it waits, all after it wait too.
    pub fn then_for(
        &mut self,
        vm_id: Option<PodId>,
        then: impl FnOnce(Result<(), PersistenceError>) + Send + 'static,
    ) {
        let waits = match vm_id {
            Some(vm_id) => self.written.contains(&vm_id),
            None => self.wrote,
        };
        match waits {
            false => then(Ok(())),
            true => self.then.push(Box::new(then)),
        }
    }

    /// Commits the batch, then runs what waited for it. Returns how many
    /// waited and how long the commit took.
    pub async fn commit(self) -> (usize, Duration) {
        let started = Instant::now();
        let kept = match self.tx {
            Ok(tx) => tx.commit().await.map_err(|e| e.to_string()),
            Err(e) => Err(format!("no transaction: {e}")),
        };
        let took = started.elapsed();
        if let Err(e) = &kept {
            error!("Persistence: The VM records were not kept: {e}");
        }
        let waited = self.then.len();
        for then in self.then {
            then(kept.clone().map_err(PersistenceError::NotKept));
        }
        (waited, took)
    }
}

fn record(row: DbVmRow) -> Result<VmRecord, PersistenceError> {
    Ok(VmRecord {
        vm_id: row.vm_id.0,
        image_uuid: row.image_uuid,
        status: VmStatus {
            state: string_to_vm_state(&row.state)?,
            last_msg: row.last_msg,
            process_id: row.pid,
        },
        config: VmConfig::decode(&*row.config_blob)?,
    })
}

async fn get_vm<'e>(
    executor: impl SqliteExecutor<'e>,
    vm_id: PodId,
) -> Result<Option<VmRecord>, PersistenceError> {
    let row = sqlx::query_as::<_, DbVmRow>(
        "SELECT vm_id, image_uuid, state, last_msg, pid, config_blob FROM vms WHERE vm_id = ?1",
    )
    .bind(DbVmId(vm_id))
    .fetch_optional(executor)
    .await?;
    row.map(record).transpose()
}

async fn list_all_vms<'e>(
    executor: impl SqliteExecutor<'e>,
) -> Result<Vec<VmRecord>, PersistenceError> {
    let rows = sqlx::query_as::<_, DbVmRow>(
        "SELECT vm_id, image_uuid, state, last_msg, pid, config_blob FROM vms",
    )
    .fetch_all(executor)
    .await?;
    rows.into_iter().map(record).collect()
}

async fn save_vm<'e>(
    executor: impl SqliteExecutor<'e>,
    vm: &VmRecord,
) -> Result<(), PersistenceError> {
    let mut config_blob = Vec::new();
    vm.config.encode(&mut config_blob)?;

    let state_str = format!("VM_STATE_{:?}", vm.status.state).to_uppercase();
    let id = DbVmId(vm.vm_id);

    sqlx::query_unchecked!(
        r#"
            INSERT OR REPLACE INTO vms (vm_id, image_uuid, state, last_msg, pid, config_blob)
            VALUES (?1, ?2, ?3, ?4, ?5, ?6)
            "#,
        id,
        vm.image_uuid,
        state_str,
        vm.status.last_msg,
        vm.status.process_id,
        config_blob,
    )
    .execute(executor)
    .await?;

    Ok(())
}

async fn update_vm<'e>(
    executor: impl SqliteExecutor<'e>,
    vm_id: PodId,
    status: Option<(VmState, &str)>,
    pid: Option<i64>,
) -> Result<bool, PersistenceError> {
    let state_str = status.map(|(state, _)| format!("VM_STATE_{state:?}").to_uppercase());
    let message = status.map(|(_, message)| message);
    let id = DbVmId(vm_id);

    let result = sqlx::query!(
        r#"
            UPDATE vms
            SET state = coalesce(?1, state), last_msg = coalesce(?2, last_msg),
                pid = coalesce(?3, pid)
            WHERE vm_id = ?4
            "#,
        state_str,
        message,
        pid,
        id,
    )
    .execute(executor)
    .await?;

    Ok(result.rows_affected() > 0)
}

async fn delete_vm<'e>(
    executor: impl SqliteExecutor<'e>,
    vm_id: PodId,
) -> Result<(), PersistenceError> {
    let id = DbVmId(vm_id);
    let result = sqlx::query!("DELETE FROM vms WHERE vm_id = ?1", id)
        .execute(executor)
        .await?;

    if result.rows_affected() == 0 {
        log::warn!("Attempted to delete VM {vm_id} from DB, but no record was found.");
    }

    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::{Arc, Mutex};

    fn record(vm_id: PodId) -> VmRecord {
        VmRecord {
            vm_id,
            image_uuid: Uuid::nil(),
            status: VmStatus {
                state: VmState::Running,
                last_msg: "up".to_string(),
                process_id: Some(7),
            },
            config: VmConfig::default(),
        }
    }

    #[tokio::test]
    async fn the_database_is_kept_in_wal_mode() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("vms.db");
        std::fs::File::create(&path).unwrap();
        let url = format!("sqlite:{}", path.display());
        let repository = VmRepository::connect(&url).await.unwrap();
        let short = PodId::parse("k7m2q9x4c1b").unwrap();
        repository.save_vm(&record(short)).await.unwrap();
        let (mode,): (String,) = sqlx::query_as("PRAGMA journal_mode")
            .fetch_one(&repository.pool)
            .await
            .unwrap();
        assert_eq!(mode, "wal");
        assert!(dir.path().join("vms.db-wal").exists());
        // Every commit syncs the log (FULL, 2), not only the checkpoints
        // (NORMAL): a reboot keeps every change that was kept.
        let (synchronous,): (i64,) = sqlx::query_as("PRAGMA synchronous")
            .fetch_one(&repository.pool)
            .await
            .unwrap();
        assert_eq!(synchronous, 2);
        // Closed, as when feosd ends: a dropped pool closes its
        // connections later, the closed one has, and the last of them
        // checkpointed the log into the database and removed it.
        repository.pool.close().await;
        assert!(
            !dir.path().join("vms.db-wal").exists(),
            "the log was not checkpointed"
        );
        // Opened again, as by the next feosd, it has what was written.
        let again = VmRepository::connect(&url).await.unwrap();
        assert!(again.get_vm(short).await.unwrap().is_some());
    }

    #[tokio::test]
    async fn vms_with_uuids_and_short_ids_live_side_by_side() {
        let repository = VmRepository::connect("sqlite::memory:").await.unwrap();
        // A VM saved before short IDs: its ID a UUID's 16 bytes.
        let old: Uuid = "8d99e180-1694-4d94-a42e-097769b89510".parse().unwrap();
        sqlx::query(
            "INSERT INTO vms (vm_id, image_uuid, state, last_msg, pid, config_blob) \
             VALUES (?1, ?2, 'VM_STATE_RUNNING', 'up', 7, x'')",
        )
        .bind(old)
        .bind(Uuid::nil())
        .execute(&repository.pool)
        .await
        .unwrap();
        let short = PodId::parse("k7m2q9x4c1b").unwrap();
        repository.save_vm(&record(short)).await.unwrap();
        // A UUID saved now is stored as before.
        let new: PodId = "11111111-2222-3333-4444-555555555555".parse().unwrap();
        repository.save_vm(&record(new)).await.unwrap();
        let types: Vec<(String,)> = sqlx::query_as("SELECT typeof(vm_id) FROM vms ORDER BY rowid")
            .fetch_all(&repository.pool)
            .await
            .unwrap();
        assert_eq!(
            types.iter().map(|(t,)| t.as_str()).collect::<Vec<_>>(),
            ["blob", "text", "blob"]
        );

        let mut ids: Vec<String> = repository
            .list_all_vms()
            .await
            .unwrap()
            .into_iter()
            .map(|vm| vm.vm_id.to_string())
            .collect();
        ids.sort();
        assert_eq!(
            ids,
            [
                "11111111-2222-3333-4444-555555555555",
                "8d99e180-1694-4d94-a42e-097769b89510",
                "k7m2q9x4c1b"
            ]
        );

        let old = PodId::Uuid(old);
        for id in [old, short] {
            let vm = repository.get_vm(id).await.unwrap().unwrap();
            assert_eq!(vm.vm_id, id);
            assert!(repository
                .update_vm(id, Some((VmState::Paused, "paused")), None)
                .await
                .unwrap());
            let vm = repository.get_vm(id).await.unwrap().unwrap();
            assert_eq!(
                (vm.status.state, vm.status.process_id),
                (VmState::Paused, Some(7))
            );
            repository.update_vm(id, None, Some(9)).await.unwrap();
            let vm = repository.get_vm(id).await.unwrap().unwrap();
            assert_eq!(
                (
                    vm.status.state,
                    vm.status.last_msg.as_str(),
                    vm.status.process_id
                ),
                (VmState::Paused, "paused", Some(9))
            );
        }
        // Upper case reads as the same UUID.
        let upper = PodId::parse("8D99E180-1694-4D94-A42E-097769B89510").unwrap();
        assert!(repository.get_vm(upper).await.unwrap().is_some());

        repository.delete_vm(old).await.unwrap();
        repository.delete_vm(short).await.unwrap();
        assert!(repository.get_vm(old).await.unwrap().is_none());
        assert!(repository.get_vm(short).await.unwrap().is_none());
        assert_eq!(repository.list_all_vms().await.unwrap().len(), 1);
    }

    /// What rests on a change waits for its commit, what rests on records
    /// the batch did not change does not, and each keeps its order.
    #[tokio::test]
    async fn what_rests_on_a_change_waits_for_its_commit() {
        let repository = VmRepository::connect("sqlite::memory:").await.unwrap();
        let (a, b) = (PodId::mint(), PodId::mint());
        repository.save_vm(&record(a)).await.unwrap();
        repository.save_vm(&record(b)).await.unwrap();
        let done = Arc::new(Mutex::new(Vec::new()));
        let note = |name: &'static str| {
            let done = done.clone();
            move |kept: Result<(), PersistenceError>| {
                assert!(kept.is_ok());
                done.lock().unwrap().push(name);
            }
        };

        let mut batch = repository.begin().await;
        batch.then_for(Some(a), note("a before"));
        batch.then_for(None, note("all before"));
        assert!(batch
            .update_vm(a, Some((VmState::Stopped, "stopped")), None)
            .await
            .unwrap());
        batch.then_for(Some(a), note("a after"));
        batch.then_for(Some(b), note("b after"));
        batch.then_for(None, note("all after"));
        // The batch reads its own change.
        let vm = batch.get_vm(a).await.unwrap().unwrap();
        assert_eq!(vm.status.state, VmState::Stopped);
        assert_eq!(*done.lock().unwrap(), ["a before", "all before", "b after"]);

        let (waited, _) = batch.commit().await;
        assert_eq!(waited, 2);
        assert_eq!(
            *done.lock().unwrap(),
            ["a before", "all before", "b after", "a after", "all after"]
        );
        let vm = repository.get_vm(a).await.unwrap().unwrap();
        assert_eq!(vm.status.state, VmState::Stopped);
    }

    /// A batch whose commit fails keeps none of its changes, and what
    /// rested on them hears so.
    #[tokio::test]
    async fn a_batch_not_kept_says_so() {
        let repository = VmRepository::connect("sqlite::memory:").await.unwrap();
        // A constraint checked at the commit, which fails it.
        sqlx::query(
            "CREATE TABLE parent (id INTEGER PRIMARY KEY); \
             CREATE TABLE child (parent INTEGER \
               REFERENCES parent (id) DEFERRABLE INITIALLY DEFERRED)",
        )
        .execute(&repository.pool)
        .await
        .unwrap();
        let a = PodId::mint();
        let heard = Arc::new(Mutex::new(None));

        let mut batch = repository.begin().await;
        batch.save_vm(&record(a)).await.unwrap();
        sqlx::query("INSERT INTO child (parent) VALUES (1)")
            .execute(batch.tx().unwrap())
            .await
            .unwrap();
        let told = heard.clone();
        batch.then_for(Some(a), move |kept| {
            *told.lock().unwrap() = Some(kept.map_err(|e| e.to_string()));
        });
        batch.commit().await;

        let heard = heard.lock().unwrap().clone().expect("told");
        assert!(
            heard
                .as_ref()
                .is_err_and(|e| e.starts_with("The VM records were not kept")),
            "{heard:?}"
        );
        assert!(repository.get_vm(a).await.unwrap().is_none());
    }
}
