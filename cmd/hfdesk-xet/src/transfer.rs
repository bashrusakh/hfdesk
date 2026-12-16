// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//! Data plane of one assigned transfer.
//!
//! A transfer owns exactly one preallocated staging payload and a set of
//! absolute, inclusive output units. This module:
//!
//! - opens the assigned staging path without create/truncate, refuses a
//!   symlink or a non-regular target, and requires exactly the declared size;
//! - reconstructs each unit through one unordered Xet range stream and writes
//!   returned chunks at their absolute position through a bounded writer that
//!   refuses overflow, out-of-unit and overlapping writes;
//! - aggregates coverage itself: an upstream end-of-stream is never accepted
//!   as proof that the unit is complete, and a unit is reported only after
//!   every one of its bytes was written exactly once and synced;
//! - aborts only its own stream group on cancellation, so sibling transfers in
//!   the same process keep running, and reports a cancelled unit as cancelled,
//!   never as completed.
//!
//! The supervisor remains the owner of the checkpoint record: a completed
//! unit report means the bytes are in the payload, not that the record has
//! accepted them.

use std::collections::BTreeMap;
use std::fs::{File, OpenOptions};
use std::io;
use std::path::Path;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use xet::XetError;
use xet::xet_session::{
    XetDownloadStreamGroup, XetFileInfo, XetSession, XetSessionBuilder, XetUnorderedDownloadStream,
};

use crate::protocol::{AuthDescriptor, ErrorClass, Unit};

/// Minimum spacing of `progress` heartbeats from the write loop. It only bounds
/// control traffic: the supervisor sees a transfer's activity within this
/// interval instead of only at unit completion, and the durable checkpoint
/// remains the only authority on completed work.
const PROGRESS_INTERVAL: Duration = Duration::from_millis(500);

/// The supervisor-assigned staging payload, opened read-write without
/// create/truncate.
#[derive(Debug)]
pub struct StagingFile {
    file: File,
}

impl StagingFile {
    /// Opens `path` for positional writes and requires a regular file of
    /// exactly `expected_size` bytes.
    ///
    /// On Unix the final path component is opened with `O_NOFOLLOW`, so a
    /// symlink is refused by the kernel instead of being followed and then
    /// checked. On Windows the final component is opened itself with
    /// `FILE_FLAG_OPEN_REPARSE_POINT`, and the opened handle is refused when it
    /// carries `FILE_ATTRIBUTE_REPARSE_POINT`, so a symlink, junction or any
    /// other reparse point can never be written through. On both, the
    /// size/type check runs on the opened handle (`fstat` / file information),
    /// never on the path, so a concurrent replacement cannot make it describe
    /// a different object. No directory is created and no byte is truncated.
    ///
    /// On platforms without a proven safe open, this reports
    /// [`ErrorClass::Unsupported`] instead of opening the path loosely.
    pub fn open_assigned(path: &Path, expected_size: i64) -> Result<Self, ErrorClass> {
        if expected_size <= 0 {
            return Err(ErrorClass::InvalidStagingPath);
        }
        let file = open_no_follow(path)?;
        let meta = file
            .metadata()
            .map_err(|_| ErrorClass::InvalidStagingPath)?;
        // Checked before `is_file` because `Metadata::is_file` only recognizes
        // symlink and mount-point tags, not every reparse point.
        if is_reparse_point(&meta) || !meta.is_file() || meta.len() != expected_size as u64 {
            return Err(ErrorClass::InvalidStagingPath);
        }
        Ok(Self { file })
    }

    /// Flushes the written payload to stable storage.
    pub fn sync(&self) -> io::Result<()> {
        self.file.sync_data()
    }

    /// Writes all of `buf` at `offset`, retrying short writes. The offset is
    /// absolute in the staging payload; callers bound it first.
    fn write_all_at(&self, buf: &[u8], offset: u64) -> io::Result<()> {
        write_all_short(buf, offset, |buf, offset| {
            positional_write(&self.file, buf, offset)
        })
    }
}

/// Writes `buf` completely by retrying `write` at advancing offsets. A write
/// that makes no progress is a hard error, and an offset that would overflow
/// is refused rather than wrapped.
fn write_all_short(
    mut buf: &[u8],
    mut offset: u64,
    mut write: impl FnMut(&[u8], u64) -> io::Result<usize>,
) -> io::Result<()> {
    while !buf.is_empty() {
        let n = write(buf, offset)?;
        if n == 0 {
            return Err(io::Error::new(
                io::ErrorKind::WriteZero,
                "staging write made no progress",
            ));
        }
        buf = &buf[n..];
        offset = offset.checked_add(n as u64).ok_or_else(|| {
            io::Error::new(io::ErrorKind::InvalidInput, "staging offset overflow")
        })?;
    }
    Ok(())
}

/// Opens without following a symlink at the final component.
#[cfg(unix)]
fn open_no_follow(path: &Path) -> Result<File, ErrorClass> {
    use std::os::unix::fs::OpenOptionsExt;

    OpenOptions::new()
        .read(true)
        .write(true)
        .custom_flags(libc::O_NOFOLLOW)
        .open(path)
        .map_err(|_| ErrorClass::InvalidStagingPath)
}

/// `FILE_FLAG_OPEN_REPARSE_POINT`: open the final component itself instead of
/// following a reparse point to its target. `std` does not export the Win32
/// constant and this crate takes no Windows dependency, so it is spelled out.
#[cfg(windows)]
const FILE_FLAG_OPEN_REPARSE_POINT: u32 = 0x0020_0000;

/// `FILE_ATTRIBUTE_REPARSE_POINT`: the object is itself a reparse point
/// (symlink, junction, cloud placeholder, ...).
#[cfg(windows)]
const FILE_ATTRIBUTE_REPARSE_POINT: u32 = 0x0000_0400;

/// Opens the final component itself on Windows: `FILE_FLAG_OPEN_REPARSE_POINT`
/// keeps the kernel from resolving a symlink, junction or other reparse point,
/// so the handle refers to the object at the path and a write can never be
/// redirected through it to a target. `StagingFile::open_assigned` then
/// refuses the handle when its attributes carry
/// `FILE_ATTRIBUTE_REPARSE_POINT`.
///
/// Only a Windows runner compiles and exercises this branch; its runtime
/// behavior is proven by a Windows CI job (`windows-latest`), not by a Unix
/// development host.
#[cfg(windows)]
fn open_no_follow(path: &Path) -> Result<File, ErrorClass> {
    use std::os::windows::fs::OpenOptionsExt;

    OpenOptions::new()
        .read(true)
        .write(true)
        .custom_flags(FILE_FLAG_OPEN_REPARSE_POINT)
        .open(path)
        .map_err(|_| ErrorClass::InvalidStagingPath)
}

/// No safe-open primitive is proven on this platform, so refuse rather than
/// follow a link or accept a non-regular target.
#[cfg(not(any(unix, windows)))]
fn open_no_follow(_path: &Path) -> Result<File, ErrorClass> {
    Err(ErrorClass::Unsupported)
}

/// Whether the opened object is itself a reparse point.
///
/// `file_attributes` covers every reparse tag; `Metadata::is_file` alone does
/// not, because it only treats symlink and mount-point tags as links.
#[cfg(windows)]
fn is_reparse_point(meta: &std::fs::Metadata) -> bool {
    use std::os::windows::fs::MetadataExt;

    meta.file_attributes() & FILE_ATTRIBUTE_REPARSE_POINT != 0
}

/// Reparse points are a Windows filesystem concept; nothing to refuse here.
#[cfg(not(windows))]
fn is_reparse_point(_meta: &std::fs::Metadata) -> bool {
    false
}

#[cfg(unix)]
fn positional_write(file: &File, buf: &[u8], offset: u64) -> io::Result<usize> {
    use std::os::unix::fs::FileExt;
    file.write_at(buf, offset)
}

#[cfg(windows)]
fn positional_write(file: &File, buf: &[u8], offset: u64) -> io::Result<usize> {
    use std::os::windows::fs::FileExt;
    file.seek_write(buf, offset)
}

#[cfg(not(any(unix, windows)))]
fn positional_write(_file: &File, _buf: &[u8], _offset: u64) -> io::Result<usize> {
    Err(io::Error::new(
        io::ErrorKind::Unsupported,
        "positional staging writes are unsupported on this platform",
    ))
}

/// Disjoint, merged half-open intervals of bytes already written for one unit.
#[derive(Debug, Default)]
struct Coverage {
    /// start -> exclusive end, sorted, non-overlapping, non-adjacent.
    spans: BTreeMap<u64, u64>,
}

impl Coverage {
    /// Records `[start, end)`. An overlap with an already covered byte is an
    /// upstream contract violation, not a harmless duplicate: the helper
    /// cannot prove the two deliveries carry identical bytes.
    fn insert(&mut self, start: u64, end: u64) -> Result<(), ErrorClass> {
        debug_assert!(start < end);
        if let Some((_, &prev_end)) = self.spans.range(..=start).next_back()
            && prev_end > start
        {
            return Err(ErrorClass::Integrity);
        }
        if let Some((&next_start, _)) = self.spans.range(start..).next()
            && next_start < end
        {
            return Err(ErrorClass::Integrity);
        }
        let mut merged_start = start;
        let mut merged_end = end;
        if let Some((&prev_start, &prev_end)) = self.spans.range(..start).next_back()
            && prev_end == start
        {
            self.spans.remove(&prev_start);
            merged_start = prev_start;
        }
        if let Some((&next_start, &next_end)) = self.spans.range(end..).next()
            && next_start == end
        {
            self.spans.remove(&next_start);
            merged_end = next_end;
        }
        self.spans.insert(merged_start, merged_end);
        Ok(())
    }

    /// Total covered bytes.
    fn covered(&self) -> u64 {
        self.spans.iter().map(|(start, end)| end - start).sum()
    }
}

/// Bounded positional writer for one assigned unit.
///
/// The unit is the write contract: any offset or length that would leave it is
/// refused before the file is touched, using subtraction order that cannot
/// overflow. Writes inside the unit may arrive in any order, as Xet
/// reconstruction completes blocks out of order.
#[derive(Debug)]
pub struct UnitWriter {
    file: Arc<StagingFile>,
    unit: Unit,
    covered: Coverage,
}

impl UnitWriter {
    /// Writer bound to one validated unit.
    pub fn new(file: Arc<StagingFile>, unit: Unit) -> Self {
        Self {
            file,
            unit,
            covered: Coverage::default(),
        }
    }

    /// Writes one upstream chunk at a unit-relative offset.
    ///
    /// Returns [`ErrorClass::Integrity`] for an out-of-unit or overlapping
    /// chunk and [`ErrorClass::LocalIo`] for a staging write failure. A
    /// partially written chunk is never reported as covered.
    pub fn write_chunk(&mut self, offset: u64, data: &[u8]) -> Result<(), ErrorClass> {
        if data.is_empty() {
            return Ok(());
        }
        let length = self.unit.length() as u64;
        let end = offset
            .checked_add(data.len() as u64)
            .ok_or(ErrorClass::Integrity)?;
        if offset > length || end > length {
            return Err(ErrorClass::Integrity);
        }
        self.covered.insert(offset, end)?;
        let absolute = (self.unit.start as u64)
            .checked_add(offset)
            .ok_or(ErrorClass::Integrity)?;
        self.file
            .write_all_at(data, absolute)
            .map_err(|_| ErrorClass::LocalIo)
    }

    /// Whether every byte of the unit was written exactly once.
    pub fn is_complete(&self) -> bool {
        self.covered.covered() == self.unit.length() as u64
    }
}

/// One upstream chunk stream for one assigned unit range.
pub trait UnitStream: Send {
    /// Next `(unit-relative offset, bytes)` chunk, or `None` at upstream end.
    /// `None` is not coverage: the caller verifies the unit itself.
    fn next_chunk(&mut self) -> Result<Option<(u64, Vec<u8>)>, ErrorClass>;
}

/// The reconstruction source of one transfer.
pub trait TransferBackend: Send + Sync {
    /// Opens the unordered stream for one assigned unit.
    fn start_unit(&self, unit: Unit) -> Result<Box<dyn UnitStream>, ErrorClass>;

    /// Aborts this transfer's streams only. Must not affect sibling transfers.
    fn cancel(&self);
}

/// Builds one backend per accepted transfer.
pub trait BackendFactory {
    /// Creates the authenticated session for `transfer_id`. Implementations
    /// must not log, format or persist the auth descriptor.
    fn create(
        &self,
        transfer_id: &str,
        auth: &AuthDescriptor,
        xet_file_id: &str,
        size: i64,
    ) -> Result<Arc<dyn TransferBackend>, ErrorClass>;
}

/// Classifies an upstream error into the fixed, non-secret protocol
/// vocabulary. The error text itself never crosses the boundary.
pub fn classify_xet_error(error: &XetError) -> ErrorClass {
    match error {
        XetError::Authentication(_) => ErrorClass::Auth,
        XetError::Network(_)
        | XetError::RateLimited(_)
        | XetError::ServerError(_)
        | XetError::Timeout(_)
        | XetError::NotFound(_) => ErrorClass::Network,
        XetError::DataIntegrity(_) => ErrorClass::Integrity,
        XetError::UserCancelled(_) | XetError::Cancelled(_) | XetError::KeyboardInterrupt => {
            ErrorClass::Cancelled
        }
        XetError::Io(_) => ErrorClass::LocalIo,
        _ => ErrorClass::Protocol,
    }
}

/// Production backend factory over the official high-level `hf-xet` API.
///
/// One `XetSession` is shared by the helper process; each transfer builds its
/// own stream group so cancellation (and any group failure) is scoped to that
/// transfer. The session is created lazily so a helper that only handshakes
/// pays no runtime cost.
pub struct XetBackendFactory {
    session: std::sync::OnceLock<Result<XetSession, ErrorClass>>,
}

impl Default for XetBackendFactory {
    fn default() -> Self {
        Self::new()
    }
}

impl XetBackendFactory {
    /// A factory that creates its session on first use.
    pub fn new() -> Self {
        Self {
            session: std::sync::OnceLock::new(),
        }
    }

    fn session(&self) -> Result<XetSession, ErrorClass> {
        self.session
            .get_or_init(|| {
                XetSessionBuilder::new()
                    .build()
                    .map_err(|error| classify_xet_error(&error))
            })
            .clone()
    }
}

impl BackendFactory for XetBackendFactory {
    fn create(
        &self,
        _transfer_id: &str,
        auth: &AuthDescriptor,
        xet_file_id: &str,
        size: i64,
    ) -> Result<Arc<dyn TransferBackend>, ErrorClass> {
        let session = self.session()?;
        let builder = session
            .new_download_stream_group()
            .map_err(|error| classify_xet_error(&error))?;
        let group = builder
            .with_endpoint(auth.cas_url())
            .with_token_info(auth.access_token().expose(), auth.expires_at())
            .build_blocking()
            .map_err(|error| classify_xet_error(&error))?;
        Ok(Arc::new(XetBackend {
            group: Arc::new(group),
            file_info: XetFileInfo::new(xet_file_id.to_string(), size as u64),
        }))
    }
}

/// One transfer's stream group and pinned file identity.
struct XetBackend {
    group: Arc<XetDownloadStreamGroup>,
    file_info: XetFileInfo,
}

impl TransferBackend for XetBackend {
    fn start_unit(&self, unit: Unit) -> Result<Box<dyn UnitStream>, ErrorClass> {
        // Units are inclusive; the API takes a half-open range. `end < size`
        // was validated by the state machine, so `end + 1` cannot overflow.
        let range = unit.start as u64..(unit.end as u64 + 1);
        let stream = self
            .group
            .download_unordered_stream_blocking(self.file_info.clone(), Some(range))
            .map_err(|error| classify_xet_error(&error))?;
        Ok(Box::new(XetUnitStream { stream }))
    }

    fn cancel(&self) {
        // Cancels only this group's task subtree and active streams.
        let _ = self.group.abort();
    }
}

struct XetUnitStream {
    stream: XetUnorderedDownloadStream,
}

impl UnitStream for XetUnitStream {
    fn next_chunk(&mut self) -> Result<Option<(u64, Vec<u8>)>, ErrorClass> {
        match self.stream.blocking_next() {
            Ok(Some((offset, bytes))) => Ok(Some((offset, bytes.to_vec()))),
            Ok(None) => Ok(None),
            Err(error) => Err(classify_xet_error(&error)),
        }
    }
}

/// Terminal result of one worker.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum WorkerOutcome {
    /// Every assigned unit was written exactly once and reported.
    Complete,
    /// Cancellation was observed; no further unit may be reported.
    Cancelled,
    /// Classified failure before exact coverage.
    Failed(ErrorClass),
}

/// Worker-to-driver events, in order. `Done` is always last.
#[derive(Debug)]
pub enum WorkerEvent {
    /// Cumulative bytes written so far. Advisory activity only: coalesced by
    /// time in the write loop and never a substitute for a completed unit.
    Progress { transfer_id: String, bytes: u64 },
    /// One assigned unit is fully written and synced.
    CompletedUnit { transfer_id: String, unit: Unit },
    /// The worker stopped; no further event follows.
    Done {
        transfer_id: String,
        outcome: WorkerOutcome,
    },
}

/// Driver-side handle of one running transfer.
pub struct WorkerHandle {
    cancelled: Arc<AtomicBool>,
    backend: Arc<dyn TransferBackend>,
    join: Option<JoinHandle<()>>,
}

impl WorkerHandle {
    /// Requests cancellation and aborts this transfer's streams. Idempotent.
    pub fn cancel(&self) {
        self.cancelled.store(true, Ordering::SeqCst);
        self.backend.cancel();
    }

    /// Reaps the worker thread. Called after its `Done` event, so it cannot
    /// block on active transfer work.
    pub fn reap(&mut self) {
        if let Some(join) = self.join.take() {
            let _ = join.join();
        }
    }
}

/// Starts one transfer worker.
///
/// The worker owns the staging handle and the backend for the duration of the
/// transfer. It never writes to stdout: the driver validates every reported
/// unit against the assignment before emitting a protocol message. `events`
/// receives the worker's ordered reports and always ends with [`WorkerEvent::Done`].
pub fn spawn_worker<S>(
    transfer_id: String,
    units: Vec<Unit>,
    file: Arc<StagingFile>,
    backend: Arc<dyn TransferBackend>,
    events: S,
) -> Result<WorkerHandle, ErrorClass>
where
    S: Fn(WorkerEvent) + Send + 'static,
{
    let cancelled = Arc::new(AtomicBool::new(false));
    let thread_cancelled = Arc::clone(&cancelled);
    let thread_backend = Arc::clone(&backend);
    let thread_id = transfer_id.clone();
    let join = thread::Builder::new()
        .name(format!("hfdesk-xet-transfer-{transfer_id}"))
        .spawn(move || {
            let outcome = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                run_units(
                    &thread_id,
                    &units,
                    &file,
                    thread_backend.as_ref(),
                    &thread_cancelled,
                    &events,
                )
            }))
            .unwrap_or(WorkerOutcome::Failed(ErrorClass::Protocol));
            events(WorkerEvent::Done {
                transfer_id: thread_id,
                outcome,
            });
        })
        .map_err(|_| ErrorClass::Protocol)?;
    Ok(WorkerHandle {
        cancelled,
        backend,
        join: Some(join),
    })
}

/// Reconstructs units in assignment order, one stream at a time, and reports a
/// unit only after exact self-aggregated coverage.
fn run_units(
    transfer_id: &str,
    units: &[Unit],
    file: &Arc<StagingFile>,
    backend: &dyn TransferBackend,
    cancelled: &AtomicBool,
    events: &(impl Fn(WorkerEvent) + ?Sized),
) -> WorkerOutcome {
    let is_cancelled = || cancelled.load(Ordering::SeqCst);
    // Cumulative bytes written for this transfer and the last heartbeat. The
    // check runs in the existing write loop: no extra thread, no timer.
    let mut written: u64 = 0;
    let mut last_heartbeat: Option<Instant> = None;
    for unit in units {
        if is_cancelled() {
            return WorkerOutcome::Cancelled;
        }
        let mut stream = match backend.start_unit(*unit) {
            Ok(stream) => stream,
            Err(class) => {
                return if is_cancelled() {
                    WorkerOutcome::Cancelled
                } else {
                    WorkerOutcome::Failed(class)
                };
            }
        };
        let mut writer = UnitWriter::new(Arc::clone(file), *unit);
        loop {
            if is_cancelled() {
                return WorkerOutcome::Cancelled;
            }
            match stream.next_chunk() {
                Ok(Some((offset, data))) => {
                    if let Err(class) = writer.write_chunk(offset, &data) {
                        return WorkerOutcome::Failed(class);
                    }
                    if data.is_empty() {
                        continue;
                    }
                    written += data.len() as u64;
                    // At most one heartbeat per interval, only when bytes
                    // advanced, and never after this loop returned (so never
                    // after the transfer completed, failed or was cancelled).
                    let now = Instant::now();
                    let due = match last_heartbeat {
                        Some(last) => now.duration_since(last) >= PROGRESS_INTERVAL,
                        None => true,
                    };
                    if due {
                        events(WorkerEvent::Progress {
                            transfer_id: transfer_id.to_string(),
                            bytes: written,
                        });
                        last_heartbeat = Some(now);
                    }
                }
                Ok(None) => break,
                Err(class) => {
                    return if is_cancelled() {
                        WorkerOutcome::Cancelled
                    } else {
                        WorkerOutcome::Failed(class)
                    };
                }
            }
        }
        if is_cancelled() {
            return WorkerOutcome::Cancelled;
        }
        // Upstream end is not coverage: the unit must be exactly covered.
        if !writer.is_complete() {
            return WorkerOutcome::Failed(ErrorClass::Integrity);
        }
        if file.sync().is_err() {
            return WorkerOutcome::Failed(ErrorClass::LocalIo);
        }
        events(WorkerEvent::CompletedUnit {
            transfer_id: transfer_id.to_string(),
            unit: *unit,
        });
    }
    WorkerOutcome::Complete
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::PathBuf;
    use std::sync::Mutex;
    use std::sync::mpsc::{self, Receiver};
    use std::time::{Duration, Instant};

    /// Unique scratch directory removed on drop.
    struct Scratch(PathBuf);

    impl Scratch {
        fn new(tag: &str) -> Self {
            use std::sync::atomic::AtomicU64;
            static COUNTER: AtomicU64 = AtomicU64::new(0);
            let path = std::env::temp_dir().join(format!(
                "hfdesk-xet-{tag}-{}-{}",
                std::process::id(),
                COUNTER.fetch_add(1, Ordering::Relaxed)
            ));
            std::fs::create_dir_all(&path).expect("scratch dir");
            Self(path)
        }

        fn file(&self, name: &str, contents: &[u8]) -> PathBuf {
            let path = self.0.join(name);
            std::fs::write(&path, contents).expect("scratch file");
            path
        }
    }

    impl Drop for Scratch {
        fn drop(&mut self) {
            let _ = std::fs::remove_dir_all(&self.0);
        }
    }

    fn staged(path: &Path, size: usize, fill: u8) -> Arc<StagingFile> {
        std::fs::write(path, vec![fill; size]).expect("preallocate");
        Arc::new(StagingFile::open_assigned(path, size as i64).expect("open assigned staging"))
    }

    #[test]
    fn assigned_staging_requires_exact_regular_file() {
        let scratch = Scratch::new("open");
        let path = scratch.file("payload.incomplete", &[0u8; 16]);
        assert!(StagingFile::open_assigned(&path, 16).is_ok());
        assert!(StagingFile::open_assigned(&path, 15).is_err());
        assert!(StagingFile::open_assigned(&path, 17).is_err());
        assert!(StagingFile::open_assigned(&path, 0).is_err());
        assert!(matches!(
            StagingFile::open_assigned(&scratch.0.join("missing"), 16),
            Err(ErrorClass::InvalidStagingPath)
        ));
        // A directory is not a regular file.
        assert!(matches!(
            StagingFile::open_assigned(&scratch.0, 16),
            Err(ErrorClass::InvalidStagingPath)
        ));
    }

    #[cfg(unix)]
    #[test]
    fn assigned_staging_refuses_a_symlink() {
        let scratch = Scratch::new("symlink");
        let target = scratch.file("target.incomplete", &[0u8; 16]);
        let link = scratch.0.join("link.incomplete");
        std::os::unix::fs::symlink(&target, &link).expect("symlink");
        assert_eq!(
            StagingFile::open_assigned(&link, 16).err(),
            Some(ErrorClass::InvalidStagingPath)
        );
    }

    // Windows-only checks for the Windows staging open. Only a Windows runner
    // compiles and runs them; this branch is never exercised on a Unix host.

    #[cfg(windows)]
    #[test]
    fn windows_assigned_staging_accepts_an_exact_regular_file() {
        let scratch = Scratch::new("win-open");
        let path = scratch.file("payload.incomplete", &[0u8; 16]);
        let file = StagingFile::open_assigned(&path, 16).expect("exact regular file");
        file.sync().expect("sync opened staging");
    }

    #[cfg(windows)]
    #[test]
    fn windows_assigned_staging_rejects_wrong_size_and_a_directory() {
        let scratch = Scratch::new("win-reject");
        let path = scratch.file("payload.incomplete", &[0u8; 16]);
        assert_eq!(
            StagingFile::open_assigned(&path, 15).err(),
            Some(ErrorClass::InvalidStagingPath)
        );
        assert_eq!(
            StagingFile::open_assigned(&path, 17).err(),
            Some(ErrorClass::InvalidStagingPath)
        );
        assert_eq!(
            StagingFile::open_assigned(&scratch.0, 16).err(),
            Some(ErrorClass::InvalidStagingPath)
        );
    }

    #[cfg(windows)]
    #[test]
    fn windows_assigned_staging_refuses_a_symlink_when_privileges_allow() {
        use std::os::windows::fs::MetadataExt;

        let scratch = Scratch::new("win-symlink");
        let target = scratch.file("target.incomplete", &[0u8; 16]);
        let link = scratch.0.join("link.incomplete");
        match std::os::windows::fs::symlink_file(&target, &link) {
            Ok(()) => {}
            // Creating a symlink needs Developer Mode or the
            // SeCreateSymbolicLinkPrivilege; skip with a message on a runner
            // that does not grant it instead of failing the suite.
            Err(error) if error.kind() == io::ErrorKind::PermissionDenied => {
                eprintln!("skipping symlink check: symlink creation not permitted: {error}");
                return;
            }
            Err(error) => panic!("create symlink: {error}"),
        }
        let attributes = std::fs::symlink_metadata(&link)
            .expect("link metadata")
            .file_attributes();
        assert_ne!(attributes & FILE_ATTRIBUTE_REPARSE_POINT, 0);
        assert_eq!(
            StagingFile::open_assigned(&link, 16).err(),
            Some(ErrorClass::InvalidStagingPath)
        );
    }

    #[cfg(windows)]
    #[test]
    fn windows_unit_writer_bounds_writes() {
        let scratch = Scratch::new("win-writer");
        let path = scratch.0.join("payload.incomplete");
        let file = staged(&path, 16, 0xAA);
        let mut writer = UnitWriter::new(file, Unit { start: 4, end: 11 });

        // The unit is an absolute inclusive range: [4, 11] holds eight
        // bytes, so offset 7 is the last in-unit byte and offset 8 is one
        // past it. Out-of-unit offsets are refused before the file is
        // touched.
        assert_eq!(writer.write_chunk(8, &[1]), Err(ErrorClass::Integrity));
        assert_eq!(writer.write_chunk(9, &[1]), Err(ErrorClass::Integrity));
        assert!(writer.write_chunk(0, &[1, 2, 3]).is_ok());
        assert_eq!(writer.write_chunk(1, &[9]), Err(ErrorClass::Integrity));
        // The inclusive boundary itself is writable.
        assert!(writer.write_chunk(7, &[4]).is_ok());

        // `seek_write` placed the accepted chunks at their absolute offsets
        // and left every byte outside the unit alone.
        let bytes = std::fs::read(&path).expect("read payload");
        assert_eq!(&bytes[4..7], &[1, 2, 3]);
        assert_eq!(&bytes[11..12], &[4]);
        assert_eq!(&bytes[..4], &[0xAA; 4]);
        assert_eq!(&bytes[7..11], &[0xAA; 4]);
        assert_eq!(&bytes[12..], &[0xAA; 4]);
    }

    #[test]
    fn unit_writer_accepts_unordered_unaligned_chunks_within_the_unit() {
        let scratch = Scratch::new("writer");
        let path = scratch.0.join("payload.incomplete");
        let file = staged(&path, 32, 0xAA);
        let mut writer = UnitWriter::new(Arc::clone(&file), Unit { start: 5, end: 20 });
        // Arrive out of order and out of alignment; together they cover the
        // 16-byte unit exactly once.
        assert!(writer.write_chunk(10, &[1, 2, 3]).is_ok());
        assert!(writer.write_chunk(0, &[4, 5]).is_ok());
        assert!(writer.write_chunk(3, &[6, 7, 8, 9, 10, 11, 12]).is_ok());
        assert!(writer.write_chunk(2, &[20]).is_ok());
        assert!(writer.write_chunk(13, &[30, 31, 32]).is_ok());
        assert!(writer.is_complete());

        let bytes = std::fs::read(&path).expect("read payload");
        assert_eq!(
            &bytes[5..21],
            &[4, 5, 20, 6, 7, 8, 9, 10, 11, 12, 1, 2, 3, 30, 31, 32]
        );
        // Outside the unit nothing changed.
        assert_eq!(&bytes[..5], &[0xAA; 5]);
        assert_eq!(&bytes[21..], &[0xAA; 11]);
    }

    #[test]
    fn unit_writer_refuses_out_of_unit_overflow_and_overlap() {
        let scratch = Scratch::new("bounds");
        let path = scratch.0.join("payload.incomplete");
        let file = staged(&path, 16, 0xAA);
        let mut writer = UnitWriter::new(file, Unit { start: 4, end: 11 });

        // One byte past the unit end.
        assert_eq!(writer.write_chunk(8, &[1]), Err(ErrorClass::Integrity));
        // Offset overflow in the offset+length computation.
        assert_eq!(
            writer.write_chunk(u64::MAX, &[1]),
            Err(ErrorClass::Integrity)
        );
        assert_eq!(writer.write_chunk(9, &[1]), Err(ErrorClass::Integrity));
        // In bounds, then an overlapping repeat is refused.
        assert!(writer.write_chunk(0, &[1, 2, 3, 4]).is_ok());
        assert_eq!(writer.write_chunk(2, &[5]), Err(ErrorClass::Integrity));
        assert_eq!(writer.write_chunk(0, &[5]), Err(ErrorClass::Integrity));
        // A gap keeps the unit incomplete.
        assert!(!writer.is_complete());
        assert!(writer.write_chunk(4, &[5, 6, 7, 8]).is_ok());
        assert!(writer.is_complete());
    }

    #[test]
    fn coverage_merges_adjacent_spans_and_tracks_total() {
        let mut coverage = Coverage::default();
        coverage.insert(4, 8).unwrap();
        coverage.insert(0, 4).unwrap();
        coverage.insert(8, 12).unwrap();
        assert_eq!(coverage.covered(), 12);
        assert_eq!(coverage.spans.len(), 1);
        assert_eq!(coverage.insert(6, 7), Err(ErrorClass::Integrity));
    }

    #[test]
    fn short_writes_are_retried_at_advancing_offsets() {
        let data = [1u8, 2, 3, 4, 5, 6, 7];
        let mut written: Vec<(u64, Vec<u8>)> = Vec::new();
        write_all_short(&data, 100, |buf, offset| {
            // Deliberately make progress of at most two bytes per call.
            let n = buf.len().min(2);
            written.push((offset, buf[..n].to_vec()));
            Ok(n)
        })
        .expect("short writes complete");
        assert_eq!(
            written,
            vec![
                (100, vec![1, 2]),
                (102, vec![3, 4]),
                (104, vec![5, 6]),
                (106, vec![7]),
            ]
        );
    }

    #[test]
    fn a_zero_length_write_is_a_hard_error() {
        let error = write_all_short(&[1, 2], 0, |_, _| Ok(0)).expect_err("no progress");
        assert_eq!(error.kind(), io::ErrorKind::WriteZero);
    }

    #[test]
    fn write_offsets_that_overflow_are_refused() {
        let error =
            write_all_short(&[1, 2], u64::MAX, |buf, _| Ok(buf.len())).expect_err("overflow");
        assert_eq!(error.kind(), io::ErrorKind::InvalidInput);
    }

    #[test]
    fn xet_errors_are_classified_without_text() {
        use xet::XetError;

        let cases = [
            (
                XetError::Authentication("token rejected".into()),
                ErrorClass::Auth,
            ),
            (
                XetError::Network("connection reset".into()),
                ErrorClass::Network,
            ),
            (XetError::Timeout("slow".into()), ErrorClass::Network),
            (XetError::RateLimited("429".into()), ErrorClass::Network),
            (XetError::ServerError("503".into()), ErrorClass::Network),
            (XetError::NotFound("missing".into()), ErrorClass::Network),
            (
                XetError::DataIntegrity("bad hash".into()),
                ErrorClass::Integrity,
            ),
            (
                XetError::UserCancelled("abort".into()),
                ErrorClass::Cancelled,
            ),
            (XetError::Cancelled("abort".into()), ErrorClass::Cancelled),
            (XetError::KeyboardInterrupt, ErrorClass::Cancelled),
            (XetError::Io("disk".into()), ErrorClass::LocalIo),
            (XetError::Internal("bug".into()), ErrorClass::Protocol),
            (XetError::Configuration("bad".into()), ErrorClass::Protocol),
            (
                XetError::WrongRuntimeMode("bad".into()),
                ErrorClass::Protocol,
            ),
        ];
        for (error, want) in cases {
            assert_eq!(classify_xet_error(&error), want, "{error:?}");
        }
    }

    // ── Progress heartbeats ─────────────────────────────────────────────

    /// Backend whose one unit yields one-byte chunks with a pause between them.
    struct PacedBackend {
        chunks: u64,
        pause: Duration,
    }

    impl TransferBackend for PacedBackend {
        fn start_unit(&self, unit: Unit) -> Result<Box<dyn UnitStream>, ErrorClass> {
            assert_eq!(unit.length() as u64, self.chunks);
            Ok(Box::new(PacedStream {
                remaining: self.chunks,
                pause: self.pause,
                offset: 0,
            }))
        }

        fn cancel(&self) {}
    }

    struct PacedStream {
        remaining: u64,
        pause: Duration,
        offset: u64,
    }

    impl UnitStream for PacedStream {
        fn next_chunk(&mut self) -> Result<Option<(u64, Vec<u8>)>, ErrorClass> {
            if self.remaining == 0 {
                return Ok(None);
            }
            if self.offset > 0 {
                std::thread::sleep(self.pause);
            }
            self.remaining -= 1;
            let offset = self.offset;
            self.offset += 1;
            Ok(Some((offset, vec![0x33])))
        }
    }

    fn progress_values(events: &[WorkerEvent]) -> Vec<u64> {
        events
            .iter()
            .filter_map(|event| match event {
                WorkerEvent::Progress { bytes, .. } => Some(*bytes),
                _ => None,
            })
            .collect()
    }

    fn run_paced_worker(tag: &str, chunks: u64, pause: Duration) -> Vec<WorkerEvent> {
        let scratch = Scratch::new(tag);
        let path = scratch.0.join("payload.incomplete");
        let file = staged(&path, chunks as usize, 0xAA);
        let (tx, rx) = mpsc::channel();
        let _worker = spawn_worker(
            format!("t-{tag}"),
            vec![Unit {
                start: 0,
                end: chunks as i64 - 1,
            }],
            file,
            Arc::new(PacedBackend { chunks, pause }),
            sink(&tx),
        )
        .expect("spawn worker");
        drain_until_done(&rx, &[&format!("t-{tag}")])
            .remove(&format!("t-{tag}"))
            .expect("worker events")
    }

    #[test]
    fn progress_is_coalesced_to_one_heartbeat_per_interval() {
        // A fast burst of 64 writes is one heartbeat, not 64 messages.
        let events = run_paced_worker("coalesced", 64, Duration::ZERO);
        assert_eq!(progress_values(&events), vec![1], "{events:?}");
        assert!(matches!(
            events.last(),
            Some(WorkerEvent::Done {
                outcome: WorkerOutcome::Complete,
                ..
            })
        ));
    }

    #[test]
    fn progress_is_monotonic_bounded_and_absent_after_the_end() {
        let events = run_paced_worker(
            "monotonic",
            3,
            PROGRESS_INTERVAL + Duration::from_millis(50),
        );
        let progress = progress_values(&events);
        if progress.len() < 2 {
            panic!("expected spaced heartbeats, got {events:?}");
        }
        let mut last = 0;
        for value in &progress {
            assert!(*value > last, "progress regressed: {progress:?}");
            assert!(
                *value <= 3,
                "progress exceeded the assignment: {progress:?}"
            );
            last = *value;
        }
        // Nothing follows the worker's terminal event, and no heartbeat is
        // emitted once it returned.
        let done_at = events
            .iter()
            .position(|event| matches!(event, WorkerEvent::Done { .. }))
            .expect("Done");
        assert_eq!(done_at, events.len() - 1, "{events:?}");
        assert!(
            !events[done_at..]
                .iter()
                .any(|event| matches!(event, WorkerEvent::Progress { .. })),
            "{events:?}"
        );
    }

    // ── Worker cancellation ─────────────────────────────────────────────

    /// Gate that blocks a stream until its backend is cancelled.
    #[derive(Default)]
    struct Gate {
        released: Mutex<bool>,
        signal: std::sync::Condvar,
        blocked: AtomicBool,
        writes: std::sync::atomic::AtomicU64,
    }

    impl Gate {
        fn release(&self) {
            *self.released.lock().expect("gate") = true;
            self.signal.notify_all();
        }

        fn wait(&self) {
            self.blocked.store(true, Ordering::SeqCst);
            let mut released = self.released.lock().expect("gate");
            while !*released {
                released = self.signal.wait(released).expect("gate");
            }
            self.blocked.store(false, Ordering::SeqCst);
        }
    }

    /// Backend whose first unit stream yields one chunk and then blocks until
    /// cancelled.
    struct BlockingBackend {
        gate: Arc<Gate>,
        chunk: Vec<u8>,
    }

    impl TransferBackend for BlockingBackend {
        fn start_unit(&self, _unit: Unit) -> Result<Box<dyn UnitStream>, ErrorClass> {
            Ok(Box::new(BlockingStream {
                gate: Arc::clone(&self.gate),
                chunk: self.chunk.clone(),
                first: true,
            }))
        }

        fn cancel(&self) {
            self.gate.release();
        }
    }

    struct BlockingStream {
        gate: Arc<Gate>,
        chunk: Vec<u8>,
        first: bool,
    }

    impl UnitStream for BlockingStream {
        fn next_chunk(&mut self) -> Result<Option<(u64, Vec<u8>)>, ErrorClass> {
            if self.first {
                self.first = false;
                self.gate
                    .writes
                    .fetch_add(self.chunk.len() as u64, Ordering::SeqCst);
                return Ok(Some((0, self.chunk.clone())));
            }
            self.gate.wait();
            Ok(None)
        }
    }

    /// Backend that yields a complete unit in two chunks.
    struct CompletingBackend;

    impl TransferBackend for CompletingBackend {
        fn start_unit(&self, unit: Unit) -> Result<Box<dyn UnitStream>, ErrorClass> {
            Ok(Box::new(CompletingStream { unit, step: 0 }))
        }

        fn cancel(&self) {}
    }

    struct CompletingStream {
        unit: Unit,
        step: u8,
    }

    impl UnitStream for CompletingStream {
        fn next_chunk(&mut self) -> Result<Option<(u64, Vec<u8>)>, ErrorClass> {
            let length = self.unit.length() as u64;
            let split = length / 2;
            match self.step {
                0 => {
                    self.step = 1;
                    Ok(Some((0, vec![0x11; split as usize])))
                }
                1 => {
                    self.step = 2;
                    Ok(Some((split, vec![0x22; (length - split) as usize])))
                }
                _ => Ok(None),
            }
        }
    }

    fn wait_until(deadline: Duration, condition: impl Fn() -> bool) {
        let start = Instant::now();
        while !condition() {
            assert!(start.elapsed() < deadline, "condition not reached in time");
            std::thread::sleep(Duration::from_millis(5));
        }
    }

    /// Collects events until `wanted` workers each delivered `Done`, keeping
    /// each transfer's events in order.
    fn drain_until_done(
        receiver: &Receiver<WorkerEvent>,
        wanted: &[&str],
    ) -> BTreeMap<String, Vec<WorkerEvent>> {
        let mut by_transfer: BTreeMap<String, Vec<WorkerEvent>> = BTreeMap::new();
        let mut done: std::collections::BTreeSet<String> = std::collections::BTreeSet::new();
        let deadline = Instant::now() + Duration::from_secs(10);
        while done.len() < wanted.len() {
            let remaining = deadline
                .checked_duration_since(Instant::now())
                .expect("workers did not finish in time");
            let event = receiver
                .recv_timeout(remaining)
                .expect("worker event before the deadline");
            match &event {
                WorkerEvent::Done { transfer_id, .. } => {
                    done.insert(transfer_id.clone());
                }
                _ => {}
            }
            if let Some(transfer_id) = event_transfer_id(&event) {
                by_transfer.entry(transfer_id).or_default().push(event);
            }
        }
        by_transfer
    }

    fn event_transfer_id(event: &WorkerEvent) -> Option<String> {
        match event {
            WorkerEvent::Progress { transfer_id, .. }
            | WorkerEvent::CompletedUnit { transfer_id, .. }
            | WorkerEvent::Done { transfer_id, .. } => Some(transfer_id.clone()),
        }
    }

    /// Worker event sink over a test channel.
    fn sink(tx: &mpsc::Sender<WorkerEvent>) -> impl Fn(WorkerEvent) + Send + 'static {
        let tx = tx.clone();
        move |event| {
            let _ = tx.send(event);
        }
    }

    #[test]
    fn cancelling_one_worker_stops_it_without_a_completed_unit_or_sibling_abort() {
        let scratch = Scratch::new("cancel");
        let cancelled_path = scratch.0.join("cancelled.incomplete");
        let sibling_path = scratch.0.join("sibling.incomplete");
        let cancelled_file = staged(&cancelled_path, 16, 0xAA);
        let sibling_file = staged(&sibling_path, 16, 0xAA);
        let (tx, rx) = mpsc::channel();

        let gate = Arc::new(Gate::default());
        let cancelled_worker = spawn_worker(
            "t-cancel".into(),
            vec![Unit { start: 0, end: 15 }],
            Arc::clone(&cancelled_file),
            Arc::new(BlockingBackend {
                gate: Arc::clone(&gate),
                chunk: vec![0x5A; 8],
            }),
            sink(&tx),
        )
        .expect("spawn cancelled worker");

        let _sibling = spawn_worker(
            "t-sibling".into(),
            vec![Unit { start: 0, end: 15 }],
            sibling_file,
            Arc::new(CompletingBackend),
            sink(&tx),
        )
        .expect("spawn sibling worker");

        // The first chunk is written before the blocking stream parks.
        wait_until(Duration::from_secs(10), || {
            gate.blocked.load(Ordering::SeqCst)
        });
        cancelled_worker.cancel();

        let mut events = drain_until_done(&rx, &["t-cancel", "t-sibling"]);

        let cancelled_events = events.remove("t-cancel").expect("cancelled events");
        assert!(
            !cancelled_events
                .iter()
                .any(|event| matches!(event, WorkerEvent::CompletedUnit { .. })),
            "{cancelled_events:?}"
        );
        assert!(matches!(
            cancelled_events.last(),
            Some(WorkerEvent::Done {
                outcome: WorkerOutcome::Cancelled,
                ..
            })
        ));

        // The sibling is untouched by the other transfer's cancellation.
        let sibling_events = events.remove("t-sibling").expect("sibling events");
        assert_eq!(
            sibling_events
                .iter()
                .filter(|event| matches!(event, WorkerEvent::CompletedUnit { .. }))
                .count(),
            1,
            "{sibling_events:?}"
        );
        assert!(matches!(
            sibling_events.last(),
            Some(WorkerEvent::Done {
                outcome: WorkerOutcome::Complete,
                ..
            })
        ));

        // Exactly the pre-cancel chunk was written; the rest of the unit was
        // never touched.
        let bytes = std::fs::read(&cancelled_path).expect("read payload");
        assert_eq!(&bytes[..8], &[0x5A; 8]);
        assert_eq!(&bytes[8..], &[0xAA; 8]);
        assert_eq!(gate.writes.load(Ordering::SeqCst), 8);
    }

    #[test]
    fn an_upstream_end_without_exact_coverage_is_a_failure() {
        struct TruncatingBackend;
        impl TransferBackend for TruncatingBackend {
            fn start_unit(&self, _unit: Unit) -> Result<Box<dyn UnitStream>, ErrorClass> {
                Ok(Box::new(TruncatingStream { step: 0 }))
            }
            fn cancel(&self) {}
        }
        struct TruncatingStream {
            step: u8,
        }
        impl UnitStream for TruncatingStream {
            fn next_chunk(&mut self) -> Result<Option<(u64, Vec<u8>)>, ErrorClass> {
                match self.step {
                    0 => {
                        self.step = 1;
                        Ok(Some((0, vec![1, 2, 3])))
                    }
                    _ => Ok(None),
                }
            }
        }

        let scratch = Scratch::new("truncate");
        let path = scratch.0.join("payload.incomplete");
        let file = staged(&path, 8, 0xAA);
        let (tx, rx) = mpsc::channel();
        let _worker = spawn_worker(
            "t-short".into(),
            vec![Unit { start: 0, end: 7 }],
            file,
            Arc::new(TruncatingBackend),
            sink(&tx),
        )
        .expect("spawn worker");

        let events = drain_until_done(&rx, &["t-short"])
            .remove("t-short")
            .expect("worker events");
        assert!(
            !events
                .iter()
                .any(|event| matches!(event, WorkerEvent::CompletedUnit { .. }))
        );
        assert!(matches!(
            events.last(),
            Some(WorkerEvent::Done {
                outcome: WorkerOutcome::Failed(ErrorClass::Integrity),
                ..
            })
        ));
    }

    #[test]
    fn a_worker_panic_becomes_a_classified_failure_and_still_reports_done() {
        struct PanickingBackend;
        impl TransferBackend for PanickingBackend {
            fn start_unit(&self, _unit: Unit) -> Result<Box<dyn UnitStream>, ErrorClass> {
                panic!("injected backend panic");
            }
            fn cancel(&self) {}
        }

        let scratch = Scratch::new("panic");
        let path = scratch.0.join("payload.incomplete");
        let file = staged(&path, 8, 0xAA);
        let (tx, rx) = mpsc::channel();
        let _worker = spawn_worker(
            "t-panic".into(),
            vec![Unit { start: 0, end: 7 }],
            file,
            Arc::new(PanickingBackend),
            sink(&tx),
        )
        .expect("spawn worker");

        let events = drain_until_done(&rx, &["t-panic"])
            .remove("t-panic")
            .expect("worker events");
        assert!(matches!(
            events.last(),
            Some(WorkerEvent::Done {
                outcome: WorkerOutcome::Failed(ErrorClass::Protocol),
                ..
            })
        ));
    }
}
