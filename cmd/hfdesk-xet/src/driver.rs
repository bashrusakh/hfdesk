// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//! Event-driven coordination of the control protocol and the transfer
//! workers.
//!
//! The helper is a single process with one control stream and up to
//! [`MAX_TRANSFERS`](crate::protocol::MAX_TRANSFERS) transfers. Input lines and
//! worker events share one queue, so the driver never blocks on stdin while a
//! transfer needs attention:
//!
//! - a `start_transfer` is validated by the state machine, then its staging
//!   payload is opened safely and its worker started;
//! - `completed_unit` is emitted only after the state machine validates the
//!   report against the assignment; `success` only through its exact-coverage
//!   gate;
//! - `cancel` aborts that transfer's stream group and is acknowledged only
//!   after the worker stopped writing - never as an optimistic reply;
//! - `shutdown` (and stdin EOF) aborts every worker and waits for them, so the
//!   process never exits with active streams;
//! - sibling transfers are independent: cancelling one never touches another.

use std::collections::BTreeMap;
use std::sync::Arc;
use std::sync::mpsc::{self, Receiver, RecvTimeoutError, Sender};
use std::time::Duration;

use crate::protocol::{
    Cancel, ClientMessage, ContinueTransfer, ErrorClass, ErrorReport, HelperMessage, StartTransfer,
    Unit, parse_client_message,
};
use crate::state::{Helper, Stop};
use crate::transfer::{
    BackendFactory, StagingFile, WorkerEvent, WorkerHandle, WorkerOutcome, spawn_worker,
};

/// How long shutdown waits for cancelled workers before the process exits
/// anyway. Upstream abort is expected to complete well within this bound.
pub const SHUTDOWN_TIMEOUT: Duration = Duration::from_secs(30);

/// One input to the driver.
#[derive(Debug)]
pub enum Event {
    /// One framed control line.
    Line(Vec<u8>),
    /// The control stream ended.
    Eof,
    /// The control line exceeded the framing bound.
    Oversize,
    /// Reading the control stream failed.
    ReadError,
    /// One transfer worker event.
    Worker(WorkerEvent),
}

/// Result of processing one event.
#[derive(Debug, PartialEq, Eq)]
pub enum Step {
    /// Keep going; write these messages in order.
    Continue(Vec<HelperMessage>),
    /// Stop the helper with this exit code after writing these messages.
    Stop {
        code: i32,
        replies: Vec<HelperMessage>,
    },
}

/// One active transfer and its driver-side bookkeeping.
struct WorkerEntry {
    handle: WorkerHandle,
    /// A cancel was requested; its acknowledgement waits for `Done`.
    cancel_requested: bool,
    /// Replies for this transfer are suppressed (shutdown or a rejected
    /// report).
    silent: bool,
}

/// Coordinates the protocol state machine with the transfer workers.
pub struct TransferSession {
    helper: Helper,
    factory: Arc<dyn BackendFactory>,
    workers: BTreeMap<String, WorkerEntry>,
    /// Set once shutdown started; no new transfer work is accepted.
    shutting_down: bool,
    /// Exit code to use once shutdown finishes (protocol violation, read
    /// failure), or 0 for a clean stop.
    fatal_code: Option<i32>,
    events: (Sender<Event>, Receiver<Event>),
}

impl TransferSession {
    /// Session over the production or an injected backend factory.
    pub fn new(factory: Arc<dyn BackendFactory>) -> Self {
        Self {
            helper: Helper::new(),
            factory,
            workers: BTreeMap::new(),
            shutting_down: false,
            fatal_code: None,
            events: mpsc::channel(),
        }
    }

    /// The first message on the wire.
    pub fn hello(&self) -> HelperMessage {
        self.helper.hello()
    }

    /// A sender for injecting control lines (used by the process entry point's
    /// reader thread and by tests).
    pub fn event_sender(&self) -> Sender<Event> {
        self.events.0.clone()
    }

    /// Next event, or `None` only when every sender is gone.
    pub fn recv(&self) -> Option<Event> {
        self.events.1.recv().ok()
    }

    /// Next event within `timeout`.
    pub fn recv_timeout(&self, timeout: Duration) -> Result<Event, RecvTimeoutError> {
        self.events.1.recv_timeout(timeout)
    }

    /// Whether shutdown started; the caller should bound how long it waits.
    pub fn is_shutting_down(&self) -> bool {
        self.shutting_down
    }

    /// Number of transfers whose worker has not reported `Done`.
    pub fn active_workers(&self) -> usize {
        self.workers.len()
    }

    /// Processes one event.
    pub fn step(&mut self, event: Event) -> Step {
        match event {
            Event::Line(line) => self.on_line(&line),
            Event::Eof => {
                self.begin_shutdown(0);
                self.maybe_stop(Vec::new())
            }
            Event::Oversize => {
                self.begin_shutdown(2);
                self.maybe_stop(vec![fatal(ErrorClass::OversizeMessage)])
            }
            Event::ReadError => {
                self.begin_shutdown(3);
                self.maybe_stop(Vec::new())
            }
            Event::Worker(event) => {
                let replies = self.on_worker(event);
                self.maybe_stop(replies)
            }
        }
    }

    fn on_line(&mut self, line: &[u8]) -> Step {
        if self.shutting_down {
            // After shutdown the only meaningful progress is worker completion.
            return Step::Continue(Vec::new());
        }
        let message = match parse_client_message(line) {
            Ok(message) => message,
            Err(class) => {
                self.begin_shutdown(2);
                return self.maybe_stop(vec![fatal(class)]);
            }
        };
        match message {
            ClientMessage::Handshake(handshake) => {
                let outcome = self.helper.handle(ClientMessage::Handshake(handshake));
                self.from_outcome(outcome)
            }
            ClientMessage::StartTransfer(start) => self.start_transfer(start),
            ClientMessage::ContinueTransfer(cont) => self.continue_transfer(cont),
            ClientMessage::Cancel(cancel) => self.cancel(cancel),
            ClientMessage::Shutdown(_) => {
                self.begin_shutdown(0);
                self.maybe_stop(Vec::new())
            }
        }
    }

    fn from_outcome(&mut self, outcome: crate::state::Outcome) -> Step {
        match outcome.stop {
            Stop::Continue => Step::Continue(outcome.replies),
            Stop::Clean => {
                self.begin_shutdown(0);
                self.maybe_stop(outcome.replies)
            }
            Stop::Protocol => {
                self.begin_shutdown(2);
                self.maybe_stop(outcome.replies)
            }
        }
    }

    fn start_transfer(&mut self, start: StartTransfer) -> Step {
        let transfer_id = start.transfer_id.clone();
        let outcome = self.helper.handle(ClientMessage::StartTransfer(start));
        if outcome.stop != Stop::Continue || !outcome.replies.is_empty() {
            return self.from_outcome(outcome);
        }
        Step::Continue(self.begin_transfer(&transfer_id))
    }

    /// Appends one unit batch to a pending assignment. Only the batch that
    /// completes the assignment activates it, and only then is its data plane
    /// launched; a rejected batch is reported like any other transfer error.
    fn continue_transfer(&mut self, cont: ContinueTransfer) -> Step {
        let transfer_id = cont.transfer_id.clone();
        let outcome = self.helper.handle(ClientMessage::ContinueTransfer(cont));
        if outcome.stop != Stop::Continue || !outcome.replies.is_empty() {
            return self.from_outcome(outcome);
        }
        if self.helper.transfer(&transfer_id).is_some() && !self.workers.contains_key(&transfer_id)
        {
            return Step::Continue(self.begin_transfer(&transfer_id));
        }
        Step::Continue(Vec::new())
    }

    /// Launches the data plane of an already validated transfer. A failure
    /// drops the assignment again: nothing may stay active without a worker.
    fn begin_transfer(&mut self, transfer_id: &str) -> Vec<HelperMessage> {
        let Some(transfer) = self.helper.transfer(transfer_id) else {
            return Vec::new();
        };
        let size = transfer.size();
        let staging = transfer.staging_path().to_path_buf();
        let units: Vec<Unit> = transfer.assigned_units().collect();
        let xet_file_id = transfer.xet_file_id().to_string();

        let file = match StagingFile::open_assigned(&staging, size) {
            Ok(file) => Arc::new(file),
            Err(class) => return self.reject_before_start(transfer_id, class),
        };
        let backend = {
            let auth = self
                .helper
                .transfer(transfer_id)
                .expect("transfer was just validated")
                .auth();
            self.factory.create(transfer_id, auth, &xet_file_id, size)
        };
        let backend = match backend {
            Ok(backend) => backend,
            Err(class) => return self.reject_before_start(transfer_id, class),
        };
        let events = self.events.0.clone();
        let sink = move |event: WorkerEvent| {
            let _ = events.send(Event::Worker(event));
        };
        match spawn_worker(transfer_id.to_string(), units, file, backend, sink) {
            Ok(handle) => {
                self.workers.insert(
                    transfer_id.to_string(),
                    WorkerEntry {
                        handle,
                        cancel_requested: false,
                        silent: false,
                    },
                );
                Vec::new()
            }
            Err(class) => self.reject_before_start(transfer_id, class),
        }
    }

    /// Drops an assignment whose data plane never launched and reports it as a
    /// PRE-START rejection. No worker started, so no Xet byte of this transfer
    /// was written and the supervisor may retry the same file over HTTP; the
    /// ordinary terminal error stays reserved for a started worker.
    fn reject_before_start(&mut self, transfer_id: &str, class: ErrorClass) -> Vec<HelperMessage> {
        self.helper.discard_transfer(transfer_id);
        vec![pre_start_error(class, transfer_id)]
    }

    fn cancel(&mut self, cancel: Cancel) -> Step {
        if let Some(entry) = self.workers.get_mut(&cancel.transfer_id) {
            if !entry.cancel_requested {
                entry.cancel_requested = true;
                entry.handle.cancel();
            }
            // The acknowledgement waits for the worker's `Done`.
            return Step::Continue(Vec::new());
        }
        let outcome = self.helper.handle(ClientMessage::Cancel(cancel));
        self.from_outcome(outcome)
    }

    fn on_worker(&mut self, event: WorkerEvent) -> Vec<HelperMessage> {
        match event {
            WorkerEvent::Progress { transfer_id, bytes } => {
                let suppressed = self.shutting_down
                    || self
                        .workers
                        .get(&transfer_id)
                        .is_none_or(|entry| entry.cancel_requested || entry.silent);
                if suppressed {
                    // A cancelled or shutting-down transfer never reports
                    // activity; its bytes stay on disk for a later resume.
                    return Vec::new();
                }
                match self.helper.report_progress(&transfer_id, bytes) {
                    Ok(message) => vec![message],
                    // Advisory activity only: an invalid heartbeat can never
                    // affect durable state, so it is dropped instead of
                    // failing the transfer.
                    Err(_) => Vec::new(),
                }
            }
            WorkerEvent::CompletedUnit { transfer_id, unit } => {
                let Some(entry) = self.workers.get(&transfer_id) else {
                    return Vec::new();
                };
                if self.shutting_down || entry.cancel_requested || entry.silent {
                    // A cancelled transfer never reports another completed
                    // unit; the bytes stay on disk for a later resume.
                    return Vec::new();
                }
                match self.helper.report_completed_unit(&transfer_id, unit) {
                    Ok(message) => vec![message],
                    Err(class) => {
                        if let Some(entry) = self.workers.get_mut(&transfer_id) {
                            entry.silent = true;
                            entry.handle.cancel();
                        }
                        vec![transfer_error(class, &transfer_id)]
                    }
                }
            }
            WorkerEvent::Done {
                transfer_id,
                outcome,
            } => {
                let Some(mut entry) = self.workers.remove(&transfer_id) else {
                    return Vec::new();
                };
                entry.handle.reap();
                if entry.silent {
                    return Vec::new();
                }
                if entry.cancel_requested || outcome == WorkerOutcome::Cancelled {
                    // Drop the assignment and acknowledge the cancellation
                    // only now that the worker stopped writing.
                    let _ = self.helper.handle(ClientMessage::Cancel(Cancel {
                        transfer_id: transfer_id.clone(),
                    }));
                    return vec![transfer_error(ErrorClass::Cancelled, &transfer_id)];
                }
                match outcome {
                    WorkerOutcome::Complete => match self.helper.finish_transfer(&transfer_id) {
                        Ok(message) => vec![message],
                        Err(class) => {
                            self.helper.discard_transfer(&transfer_id);
                            vec![transfer_error(class, &transfer_id)]
                        }
                    },
                    WorkerOutcome::Failed(class) => {
                        self.helper.discard_transfer(&transfer_id);
                        vec![transfer_error(class, &transfer_id)]
                    }
                    WorkerOutcome::Cancelled => {
                        vec![transfer_error(ErrorClass::Cancelled, &transfer_id)]
                    }
                }
            }
        }
    }

    /// Stops accepting work, aborts every worker and suppresses their pending
    /// reports. Idempotent.
    fn begin_shutdown(&mut self, code: i32) {
        if self.shutting_down {
            return;
        }
        self.shutting_down = true;
        self.fatal_code = (code != 0).then_some(code);
        for entry in self.workers.values_mut() {
            entry.cancel_requested = true;
            entry.silent = true;
            entry.handle.cancel();
        }
    }

    /// Stops once shutdown has no worker left; otherwise keeps draining.
    fn maybe_stop(&mut self, replies: Vec<HelperMessage>) -> Step {
        if !self.shutting_down || !self.workers.is_empty() {
            return Step::Continue(replies);
        }
        // All writers stopped: drop the remaining assignments and their auth.
        if self.helper.active_transfers() > 0 {
            self.helper
                .handle(ClientMessage::Shutdown(crate::protocol::Shutdown {}));
        }
        Step::Stop {
            code: self.fatal_code.unwrap_or(0),
            replies,
        }
    }
}

fn transfer_error(class: ErrorClass, transfer_id: &str) -> HelperMessage {
    HelperMessage::Error(ErrorReport {
        class,
        fatal: false,
        transfer_id: Some(transfer_id.to_string()),
        pre_start: false,
    })
}

/// A rejection issued before any worker started. The class keeps the
/// underlying cause, so diagnostics stay meaningful for a supervisor that
/// knows the flag; an older one still sees the same classified error.
fn pre_start_error(class: ErrorClass, transfer_id: &str) -> HelperMessage {
    HelperMessage::Error(ErrorReport {
        class,
        fatal: false,
        transfer_id: Some(transfer_id.to_string()),
        pre_start: true,
    })
}

fn fatal(class: ErrorClass) -> HelperMessage {
    HelperMessage::Error(ErrorReport {
        class,
        fatal: true,
        transfer_id: None,
        pre_start: false,
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::protocol::PROTOCOL_VERSION;
    use crate::transfer::{TransferBackend, UnitStream};
    use std::path::{Path, PathBuf};
    use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
    use std::sync::{Condvar, Mutex};
    use std::time::Instant;

    // ── Scratch files ───────────────────────────────────────────────────

    struct Scratch(PathBuf);

    impl Scratch {
        fn new(tag: &str) -> Self {
            static COUNTER: AtomicU64 = AtomicU64::new(0);
            let path = std::env::temp_dir().join(format!(
                "hfdesk-xet-driver-{tag}-{}-{}",
                std::process::id(),
                COUNTER.fetch_add(1, Ordering::Relaxed)
            ));
            std::fs::create_dir_all(&path).expect("scratch dir");
            Self(path)
        }

        fn staged(&self, name: &str, size: usize) -> PathBuf {
            let path = self.0.join(name);
            std::fs::write(&path, vec![0xAAu8; size]).expect("staging file");
            path
        }
    }

    impl Drop for Scratch {
        fn drop(&mut self) {
            let _ = std::fs::remove_dir_all(&self.0);
        }
    }

    // ── Fake backends ───────────────────────────────────────────────────

    /// Gate that blocks a stream until its backend is cancelled.
    #[derive(Default)]
    struct Gate {
        released: Mutex<bool>,
        signal: Condvar,
        blocked: AtomicBool,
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

    struct BlockingBackend {
        gate: Arc<Gate>,
    }

    impl TransferBackend for BlockingBackend {
        fn start_unit(&self, _unit: Unit) -> Result<Box<dyn UnitStream>, ErrorClass> {
            Ok(Box::new(BlockingStream {
                gate: Arc::clone(&self.gate),
                first: true,
            }))
        }

        fn cancel(&self) {
            self.gate.release();
        }
    }

    struct BlockingStream {
        gate: Arc<Gate>,
        first: bool,
    }

    impl UnitStream for BlockingStream {
        fn next_chunk(&mut self) -> Result<Option<(u64, Vec<u8>)>, ErrorClass> {
            if self.first {
                self.first = false;
                return Ok(Some((0, vec![0x5A; 4])));
            }
            self.gate.wait();
            Ok(None)
        }
    }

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
            let split = length - 3;
            match self.step {
                0 => {
                    self.step = 1;
                    Ok(Some((0, vec![0x11; split as usize])))
                }
                1 => {
                    self.step = 2;
                    Ok(Some((split, vec![0x22; 3])))
                }
                _ => Ok(None),
            }
        }
    }

    /// Creates a blocking backend for transfer IDs starting with `block`, a
    /// failing one for `fail`, a completing one otherwise.
    #[derive(Default)]
    struct FakeFactory {
        /// When set, every backend construction fails with this class.
        create_error: Option<ErrorClass>,
    }

    impl BackendFactory for FakeFactory {
        fn create(
            &self,
            transfer_id: &str,
            _auth: &crate::protocol::AuthDescriptor,
            _xet_file_id: &str,
            _size: i64,
        ) -> Result<Arc<dyn TransferBackend>, ErrorClass> {
            if let Some(class) = self.create_error {
                return Err(class);
            }
            if transfer_id.starts_with("block") {
                Ok(Arc::new(BlockingBackend {
                    gate: Arc::new(Gate::default()),
                }))
            } else if transfer_id.starts_with("fail") {
                Ok(Arc::new(FailingBackend))
            } else {
                Ok(Arc::new(CompletingBackend))
            }
        }
    }

    /// Backend whose unit streams fail immediately: a worker that already
    /// started reports its ordinary terminal error.
    struct FailingBackend;

    impl TransferBackend for FailingBackend {
        fn start_unit(&self, _unit: Unit) -> Result<Box<dyn UnitStream>, ErrorClass> {
            Err(ErrorClass::Network)
        }

        fn cancel(&self) {}
    }

    // ── Protocol lines ──────────────────────────────────────────────────

    fn handshake_line() -> Vec<u8> {
        format!("{{\"type\":\"handshake\",\"protocol\":{PROTOCOL_VERSION}}}").into_bytes()
    }

    fn start_line(transfer_id: &str, size: i64, staging: &Path, units: &[(i64, i64)]) -> Vec<u8> {
        start_line_with_total(transfer_id, size, staging, units, units.len())
    }

    fn start_line_with_total(
        transfer_id: &str,
        size: i64,
        staging: &Path,
        units: &[(i64, i64)],
        unit_total: usize,
    ) -> Vec<u8> {
        let units = units
            .iter()
            .map(|(start, end)| serde_json::json!({"start": start, "end": end}))
            .collect::<Vec<_>>();
        // Built with serde_json rather than format! so a Windows staging path
        // (with backslashes) stays one valid JSON string.
        serde_json::json!({
            "type": "start_transfer",
            "transfer_id": transfer_id,
            "xet_file_id": "a".repeat(64),
            "size": size,
            "units": units,
            "unit_total": unit_total,
            "staging_path": staging.to_string_lossy(),
            "auth": {
                "cas_url": "https://cas.example.test/xet",
                "access_token": "synthetic-token",
                "expires_at": 1700000000u64,
            },
        })
        .to_string()
        .into_bytes()
    }

    fn continue_line(transfer_id: &str, units: &[(i64, i64)]) -> Vec<u8> {
        let units = units
            .iter()
            .map(|(start, end)| serde_json::json!({"start": start, "end": end}))
            .collect::<Vec<_>>();
        serde_json::json!({
            "type": "continue_transfer",
            "transfer_id": transfer_id,
            "units": units,
        })
        .to_string()
        .into_bytes()
    }

    fn cancel_line(transfer_id: &str) -> Vec<u8> {
        format!("{{\"type\":\"cancel\",\"transfer_id\":\"{transfer_id}\"}}").into_bytes()
    }

    fn shutdown_line() -> Vec<u8> {
        b"{\"type\":\"shutdown\"}".to_vec()
    }

    fn session() -> TransferSession {
        TransferSession::new(Arc::new(FakeFactory::default()))
    }

    fn replies_of(step: Step) -> Vec<HelperMessage> {
        match step {
            Step::Continue(replies) => replies,
            Step::Stop { replies, .. } => replies,
        }
    }

    /// Session with one blocking transfer already parked mid-unit.
    fn session_with_blocking(staging: &Path) -> TransferSession {
        let mut session = session();
        session.step(Event::Line(handshake_line()));
        session.step(Event::Line(start_line("block-1", 16, staging, &[(0, 15)])));
        let deadline = Instant::now() + Duration::from_secs(10);
        while std::fs::read(staging).expect("payload")[..4] != [0x5A; 4] {
            assert!(Instant::now() < deadline, "transfer did not start");
            std::thread::sleep(Duration::from_millis(5));
        }
        session
    }

    /// Pumps worker events until `count` transfers delivered `Done`, returning
    /// each transfer's replies in order.
    fn pump_until_done(
        session: &mut TransferSession,
        count: usize,
    ) -> BTreeMap<String, Vec<HelperMessage>> {
        let mut replies_by_transfer: BTreeMap<String, Vec<HelperMessage>> = BTreeMap::new();
        let mut done = 0usize;
        let deadline = Instant::now() + Duration::from_secs(10);
        while done < count {
            let remaining = deadline
                .checked_duration_since(Instant::now())
                .expect("workers did not finish in time");
            let event = session.recv_timeout(remaining).expect("worker event");
            let is_done = matches!(&event, Event::Worker(WorkerEvent::Done { .. }));
            let transfer_id = match &event {
                Event::Worker(WorkerEvent::Progress { transfer_id, .. })
                | Event::Worker(WorkerEvent::CompletedUnit { transfer_id, .. })
                | Event::Worker(WorkerEvent::Done { transfer_id, .. }) => Some(transfer_id.clone()),
                _ => None,
            };
            let step = session.step(event);
            if let Some(transfer_id) = transfer_id {
                replies_by_transfer
                    .entry(transfer_id)
                    .or_default()
                    .extend(replies_of(step));
            }
            if is_done {
                done += 1;
            }
        }
        replies_by_transfer
    }

    /// Drops advisory progress heartbeats, which any running transfer may emit.
    fn without_progress(replies: &[HelperMessage]) -> Vec<&HelperMessage> {
        replies
            .iter()
            .filter(|reply| !matches!(reply, HelperMessage::Progress(_)))
            .collect()
    }

    /// Next event that is not an advisory progress heartbeat.
    fn next_non_progress(session: &mut TransferSession) -> Event {
        loop {
            let event = session
                .recv_timeout(Duration::from_secs(10))
                .expect("worker event");
            if !matches!(event, Event::Worker(WorkerEvent::Progress { .. })) {
                return event;
            }
        }
    }

    // ── Tests ──────────────────────────────────────────────────────────

    #[test]
    fn handshake_then_start_runs_a_transfer_to_success() {
        let scratch = Scratch::new("success");
        let staging = scratch.staged("payload.incomplete", 16);
        let mut session = session();

        assert!(matches!(
            session.step(Event::Line(handshake_line())),
            Step::Continue(_)
        ));
        assert_eq!(
            session.step(Event::Line(start_line("t-1", 16, &staging, &[(0, 15)]))),
            Step::Continue(Vec::new())
        );
        let replies = pump_until_done(&mut session, 1);
        let replies = &replies["t-1"];
        assert!(
            matches!(
                without_progress(replies).as_slice(),
                [HelperMessage::CompletedUnit(_), HelperMessage::Success(_)]
            ),
            "{replies:?}"
        );
        // Exact bytes were written to the assigned unit.
        let bytes = std::fs::read(&staging).expect("payload");
        assert_eq!(&bytes[..13], &[0x11; 13]);
        assert_eq!(&bytes[13..], &[0x22; 3]);
        assert_eq!(session.active_workers(), 0);
    }

    #[test]
    fn batched_start_launches_the_worker_only_after_the_last_batch() {
        let scratch = Scratch::new("batched");
        let staging = scratch.staged("payload.incomplete", 16);
        let mut session = session();
        session.step(Event::Line(handshake_line()));

        // The first batch is held: no worker may see a partial assignment.
        assert_eq!(
            session.step(Event::Line(start_line_with_total(
                "t-1",
                16,
                &staging,
                &[(0, 7)],
                2
            ))),
            Step::Continue(Vec::new())
        );
        assert_eq!(session.active_workers(), 0);

        // The last batch completes it and launches the worker.
        assert_eq!(
            session.step(Event::Line(continue_line("t-1", &[(8, 15)]))),
            Step::Continue(Vec::new())
        );
        let replies = pump_until_done(&mut session, 1);
        let completed = replies["t-1"]
            .iter()
            .filter(|reply| matches!(reply, HelperMessage::CompletedUnit(_)))
            .count();
        assert_eq!(completed, 2, "{:?}", replies["t-1"]);
        assert!(
            matches!(replies["t-1"].last(), Some(HelperMessage::Success(_))),
            "{:?}",
            replies["t-1"]
        );
        assert_eq!(session.active_workers(), 0);
    }

    #[test]
    fn cancel_is_acknowledged_only_after_the_worker_stopped() {
        let scratch = Scratch::new("cancel");
        let staging = scratch.staged("payload.incomplete", 16);
        let mut session = session();
        session.step(Event::Line(handshake_line()));
        session.step(Event::Line(start_line("block-1", 16, &staging, &[(0, 15)])));

        // The worker writes its first chunk and then parks mid-unit.
        let deadline = Instant::now() + Duration::from_secs(10);
        while std::fs::read(&staging).expect("payload")[..4] != [0x5A; 4] {
            assert!(Instant::now() < deadline, "first chunk not written");
            std::thread::sleep(Duration::from_millis(5));
        }

        // Cancelling aborts the stream but must not answer optimistically.
        assert_eq!(
            session.step(Event::Line(cancel_line("block-1"))),
            Step::Continue(Vec::new()),
            "cancel must be deferred"
        );

        let replies = pump_until_done(&mut session, 1);
        let replies = &replies["block-1"];
        assert!(
            matches!(
                replies.as_slice(),
                [HelperMessage::Error(ErrorReport {
                    class: ErrorClass::Cancelled,
                    ..
                })]
            ),
            "{replies:?}"
        );
        // No completed unit was reported for the cancelled transfer, and the
        // rest of its unit was never written.
        let bytes = std::fs::read(&staging).expect("payload");
        assert_eq!(&bytes[..4], &[0x5A; 4]);
        assert_eq!(&bytes[4..], &[0xAA; 12]);
    }

    #[test]
    fn cancelling_one_transfer_does_not_abort_a_sibling() {
        let scratch = Scratch::new("sibling");
        let blocking = scratch.staged("blocking.incomplete", 16);
        let completing = scratch.staged("completing.incomplete", 16);
        let mut session = session();
        session.step(Event::Line(handshake_line()));
        session.step(Event::Line(start_line(
            "block-1",
            16,
            &blocking,
            &[(0, 15)],
        )));
        session.step(Event::Line(start_line(
            "complete-1",
            16,
            &completing,
            &[(0, 15)],
        )));

        let deadline = Instant::now() + Duration::from_secs(10);
        while std::fs::read(&blocking).expect("payload")[..4] != [0x5A; 4] {
            assert!(Instant::now() < deadline, "blocking transfer did not start");
            std::thread::sleep(Duration::from_millis(5));
        }
        assert_eq!(
            session.step(Event::Line(cancel_line("block-1"))),
            Step::Continue(Vec::new())
        );

        let replies = pump_until_done(&mut session, 2);
        assert!(matches!(
            replies["block-1"].as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::Cancelled,
                ..
            })]
        ));
        assert!(matches!(
            without_progress(&replies["complete-1"]).as_slice(),
            [HelperMessage::CompletedUnit(_), HelperMessage::Success(_)]
        ));
    }

    #[test]
    fn shutdown_waits_for_active_workers_before_stopping() {
        let scratch = Scratch::new("shutdown");
        let staging = scratch.staged("payload.incomplete", 16);
        let mut session = session();
        session.step(Event::Line(handshake_line()));
        session.step(Event::Line(start_line("block-1", 16, &staging, &[(0, 15)])));

        let deadline = Instant::now() + Duration::from_secs(10);
        while std::fs::read(&staging).expect("payload")[..4] != [0x5A; 4] {
            assert!(Instant::now() < deadline, "transfer did not start");
            std::thread::sleep(Duration::from_millis(5));
        }

        // Shutdown aborts the worker but does not stop before it is gone.
        assert_eq!(
            session.step(Event::Line(shutdown_line())),
            Step::Continue(Vec::new())
        );
        assert!(session.is_shutting_down());
        let event = next_non_progress(&mut session);
        assert_eq!(
            session.step(event),
            Step::Stop {
                code: 0,
                replies: Vec::new()
            }
        );
    }

    #[test]
    fn shutdown_without_workers_stops_immediately() {
        let mut session = session();
        session.step(Event::Line(handshake_line()));
        assert_eq!(
            session.step(Event::Line(shutdown_line())),
            Step::Stop {
                code: 0,
                replies: Vec::new()
            }
        );
    }

    #[test]
    fn eof_stops_without_workers_and_waits_with_them() {
        let scratch = Scratch::new("eof");
        let staging = scratch.staged("payload.incomplete", 16);
        let mut session = session();
        session.step(Event::Line(handshake_line()));
        assert_eq!(
            session.step(Event::Eof),
            Step::Stop {
                code: 0,
                replies: Vec::new()
            }
        );

        let mut session = session_with_blocking(&staging);
        assert_eq!(session.step(Event::Eof), Step::Continue(Vec::new()));
        let event = next_non_progress(&mut session);
        assert!(matches!(
            session.step(event),
            Step::Stop { code: 0, replies } if replies.is_empty()
        ));
    }

    #[test]
    fn invalid_staging_is_rejected_and_the_assignment_is_dropped() {
        let scratch = Scratch::new("invalid");
        let missing = scratch.0.join("missing.incomplete");
        let mut session = session();
        session.step(Event::Line(handshake_line()));

        let replies =
            replies_of(session.step(Event::Line(start_line("t-1", 16, &missing, &[(0, 15)]))));
        assert!(matches!(
            replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::InvalidStagingPath,
                fatal: false,
                transfer_id: Some(id),
                pre_start: true,
            })] if id == "t-1"
        ));
        assert_eq!(session.active_workers(), 0);
        // The assignment is gone, so a later cancel is unknown.
        let replies = replies_of(session.step(Event::Line(cancel_line("t-1"))));
        assert!(matches!(
            replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::UnknownTransfer,
                ..
            })]
        ));
    }

    #[test]
    fn duplicate_cancel_is_idempotent_while_pending() {
        let scratch = Scratch::new("dup-cancel");
        let staging = scratch.staged("payload.incomplete", 16);
        let mut session = session_with_blocking(&staging);
        assert_eq!(
            session.step(Event::Line(cancel_line("block-1"))),
            Step::Continue(Vec::new())
        );
        assert_eq!(
            session.step(Event::Line(cancel_line("block-1"))),
            Step::Continue(Vec::new())
        );
        let replies = pump_until_done(&mut session, 1);
        assert_eq!(replies["block-1"].len(), 1, "{:?}", replies["block-1"]);
    }

    #[test]
    fn backend_construction_failure_is_a_pre_start_rejection() {
        let scratch = Scratch::new("backend-fail");
        let staging = scratch.staged("payload.incomplete", 16);
        let mut session = TransferSession::new(Arc::new(FakeFactory {
            create_error: Some(ErrorClass::Auth),
            ..FakeFactory::default()
        }));
        session.step(Event::Line(handshake_line()));

        let replies =
            replies_of(session.step(Event::Line(start_line("t-1", 16, &staging, &[(0, 15)]))));
        assert!(
            matches!(
                replies.as_slice(),
                [HelperMessage::Error(ErrorReport {
                    class: ErrorClass::Auth,
                    fatal: false,
                    transfer_id: Some(id),
                    pre_start: true,
                })] if id == "t-1"
            ),
            "{replies:?}"
        );
        // The assignment is dropped, so a later cancel is unknown.
        let replies = replies_of(session.step(Event::Line(cancel_line("t-1"))));
        assert!(matches!(
            replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::UnknownTransfer,
                ..
            })]
        ));
    }

    #[test]
    fn started_worker_failure_keeps_its_terminal_error() {
        let scratch = Scratch::new("worker-fail");
        let staging = scratch.staged("payload.incomplete", 16);
        let mut session = session();
        session.step(Event::Line(handshake_line()));
        assert_eq!(
            session.step(Event::Line(start_line("fail-1", 16, &staging, &[(0, 15)]))),
            Step::Continue(Vec::new())
        );

        let replies = pump_until_done(&mut session, 1);
        assert!(
            matches!(
                replies["fail-1"].as_slice(),
                [HelperMessage::Error(ErrorReport {
                    class: ErrorClass::Network,
                    fatal: false,
                    transfer_id: Some(id),
                    pre_start: false,
                })] if id == "fail-1"
            ),
            "{:?}",
            replies["fail-1"]
        );
    }

    #[test]
    fn progress_is_validated_and_suppressed_after_cancel() {
        let scratch = Scratch::new("progress");
        let staging = scratch.staged("payload.incomplete", 16);
        let mut session = session_with_blocking(&staging);

        let forward = |session: &mut TransferSession, bytes: u64| -> Vec<HelperMessage> {
            replies_of(session.step(Event::Worker(WorkerEvent::Progress {
                transfer_id: "block-1".to_string(),
                bytes,
            })))
        };
        assert!(
            matches!(
                forward(&mut session, 4).as_slice(),
                [HelperMessage::Progress(_)]
            ),
            "a valid heartbeat is forwarded"
        );
        // Repeated, regressed and out-of-range reports are dropped.
        assert!(forward(&mut session, 4).is_empty());
        assert!(forward(&mut session, 2).is_empty());
        assert!(forward(&mut session, 17).is_empty());
        assert!(matches!(
            forward(&mut session, 8).as_slice(),
            [HelperMessage::Progress(_)]
        ));

        // Once cancelled, the transfer never reports activity again.
        session.step(Event::Line(cancel_line("block-1")));
        assert!(forward(&mut session, 12).is_empty());
        let replies = pump_until_done(&mut session, 1);
        assert!(
            matches!(
                replies["block-1"].as_slice(),
                [HelperMessage::Error(ErrorReport {
                    class: ErrorClass::Cancelled,
                    ..
                })]
            ),
            "{:?}",
            replies["block-1"]
        );
    }

    #[test]
    fn pre_start_and_terminal_errors_differ_only_by_the_flag() {
        let pre = pre_start_error(ErrorClass::Unsupported, "t-1");
        let terminal = transfer_error(ErrorClass::Unsupported, "t-1");
        let (pre, terminal) = match (pre, terminal) {
            (HelperMessage::Error(pre), HelperMessage::Error(terminal)) => (pre, terminal),
            other => panic!("unexpected {other:?}"),
        };
        assert_eq!(pre.class, terminal.class);
        assert_eq!(pre.transfer_id, terminal.transfer_id);
        assert!(pre.pre_start);
        assert!(!terminal.pre_start);
    }
}
