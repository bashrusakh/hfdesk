// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//! Minimal in-memory helper state machine.
//!
//! This module tracks the handshake phase and the transfers assigned to one
//! helper instance. It performs no CAS access and no reconstruction: a started
//! transfer is held until it is cancelled, shut down, or (from the future
//! reconstruction driver) completed unit by unit. Completed-unit and success
//! messages are produced only by validated state transitions, never by
//! optimistic progress.

use std::collections::{BTreeMap, BTreeSet};
use std::path::{Path, PathBuf};

use crate::protocol::{
    AuthDescriptor, Cancel, ClientMessage, CompletedUnit, ContinueTransfer, ErrorClass,
    ErrorReport, Handshake, Hello, HelperMessage, MAX_TRANSFERS, PROTOCOL_VERSION, Progress,
    StartTransfer, Success, Unit, valid_staging_path, valid_transfer_id, valid_unit_batch,
    valid_units, valid_xet_file_id,
};

/// Handshake phase of one helper instance.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Phase {
    AwaitingHandshake,
    Ready,
}

/// One active transfer assignment.
#[derive(Debug)]
pub struct TransferState {
    xet_file_id: String,
    size: i64,
    assigned: BTreeSet<Unit>,
    completed: BTreeSet<Unit>,
    /// Last accepted cumulative write progress. Advisory only: it never
    /// advances coverage.
    progress: u64,
    staging: PathBuf,
    /// Held for the CAS session. Never exposed, never formatted.
    #[allow(dead_code)]
    auth: AuthDescriptor,
}

impl TransferState {
    /// Expected output size.
    pub fn size(&self) -> i64 {
        self.size
    }

    /// Assigned staging payload.
    pub fn staging_path(&self) -> &Path {
        &self.staging
    }

    /// Assigned units in ascending order.
    pub fn assigned_units(&self) -> impl Iterator<Item = Unit> + '_ {
        self.assigned.iter().copied()
    }

    /// Units already reported complete.
    pub fn completed_units(&self) -> impl Iterator<Item = Unit> + '_ {
        self.completed.iter().copied()
    }

    /// Xet file identity for this transfer.
    pub fn xet_file_id(&self) -> &str {
        &self.xet_file_id
    }

    /// Minimal CAS session descriptor. The data plane reads it once to build
    /// the authenticated stream group and never formats it.
    pub fn auth(&self) -> &AuthDescriptor {
        &self.auth
    }
}

/// One assignment whose units are still arriving in batches.
///
/// The worker starts only when the last batch turned it into a
/// [`TransferState`]. It holds exactly what the start message carried, plus
/// the units accumulated so far, so a rejected or abandoned continuation can
/// be dropped whole.
#[derive(Debug)]
struct PendingTransfer {
    xet_file_id: String,
    size: i64,
    unit_total: usize,
    assigned: BTreeSet<Unit>,
    /// One past the end of the last accumulated unit: the next batch must
    /// start at or after it.
    next_start: i64,
    staging: PathBuf,
    auth: AuthDescriptor,
}

impl PendingTransfer {
    /// Completes the assignment: the accumulated units become one active
    /// transfer with no unit reported yet.
    fn into_transfer(self) -> TransferState {
        TransferState {
            xet_file_id: self.xet_file_id,
            size: self.size,
            assigned: self.assigned,
            completed: BTreeSet::new(),
            progress: 0,
            staging: self.staging,
            auth: self.auth,
        }
    }
}

/// Why the helper stops reading the control stream.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Stop {
    /// Keep processing messages.
    Continue,
    /// Clean shutdown requested by the client.
    Clean,
    /// Protocol violation; the helper exits non-zero after reporting it.
    Protocol,
}

/// Result of processing one client message.
#[derive(Debug)]
pub struct Outcome {
    /// Messages to write, in order.
    pub replies: Vec<HelperMessage>,
    /// Whether and why the helper must stop reading.
    pub stop: Stop,
}

impl Outcome {
    fn silent() -> Self {
        Self {
            replies: Vec::new(),
            stop: Stop::Continue,
        }
    }

    fn reply(message: HelperMessage) -> Self {
        Self {
            replies: vec![message],
            stop: Stop::Continue,
        }
    }

    fn reject(class: ErrorClass, transfer_id: Option<String>) -> Self {
        Self::reply(HelperMessage::Error(ErrorReport {
            class,
            fatal: false,
            transfer_id,
            pre_start: false,
        }))
    }

    fn fatal(class: ErrorClass, transfer_id: Option<String>) -> Self {
        Self {
            replies: vec![HelperMessage::Error(ErrorReport {
                class,
                fatal: true,
                transfer_id,
                pre_start: false,
            })],
            stop: Stop::Protocol,
        }
    }
}

/// One helper instance: handshake phase plus bounded active transfers and
/// assignments whose unit batches are still arriving.
#[derive(Debug)]
pub struct Helper {
    phase: Phase,
    transfers: BTreeMap<String, TransferState>,
    pending: BTreeMap<String, PendingTransfer>,
}

impl Default for Helper {
    fn default() -> Self {
        Self::new()
    }
}

impl Helper {
    /// A helper that has not completed the handshake yet.
    pub fn new() -> Self {
        Self {
            phase: Phase::AwaitingHandshake,
            transfers: BTreeMap::new(),
            pending: BTreeMap::new(),
        }
    }

    /// Current handshake phase.
    pub fn phase(&self) -> Phase {
        self.phase
    }

    /// Number of active transfers.
    pub fn active_transfers(&self) -> usize {
        self.transfers.len()
    }

    /// Number of assignments whose unit batches are still arriving.
    pub fn pending_transfers(&self) -> usize {
        self.pending.len()
    }

    /// The state of one active transfer, if any.
    pub fn transfer(&self, transfer_id: &str) -> Option<&TransferState> {
        self.transfers.get(transfer_id)
    }

    /// The first message on the wire: versions and protocol agreement.
    pub fn hello(&self) -> HelperMessage {
        HelperMessage::Hello(Hello {
            protocol: PROTOCOL_VERSION,
            helper_version: env!("CARGO_PKG_VERSION").to_string(),
            hf_xet_version: crate::protocol::hf_xet_version().map(str::to_string),
        })
    }

    /// Processes one client message.
    pub fn handle(&mut self, message: ClientMessage) -> Outcome {
        match message {
            ClientMessage::Handshake(handshake) => self.handshake(handshake),
            ClientMessage::StartTransfer(start) => self.start_transfer(start),
            ClientMessage::ContinueTransfer(cont) => self.continue_transfer(cont),
            ClientMessage::Cancel(cancel) => self.cancel(cancel),
            ClientMessage::Shutdown(_) => self.shutdown(),
        }
    }

    fn handshake(&mut self, handshake: Handshake) -> Outcome {
        if self.phase != Phase::AwaitingHandshake {
            return Outcome::fatal(ErrorClass::DuplicateHandshake, None);
        }
        if handshake.protocol != PROTOCOL_VERSION {
            return Outcome::fatal(ErrorClass::VersionMismatch, None);
        }
        self.phase = Phase::Ready;
        Outcome::reply(HelperMessage::HandshakeOk(crate::protocol::HandshakeOk {
            protocol: PROTOCOL_VERSION,
        }))
    }

    fn start_transfer(&mut self, start: StartTransfer) -> Outcome {
        if self.phase != Phase::Ready {
            return Outcome::fatal(ErrorClass::HandshakeRequired, None);
        }
        if !valid_transfer_id(&start.transfer_id) {
            return Outcome::reject(ErrorClass::InvalidTransfer, None);
        }
        let transfer_id = start.transfer_id;
        if self.transfers.contains_key(&transfer_id) || self.pending.contains_key(&transfer_id) {
            return Outcome::reject(ErrorClass::DuplicateTransfer, Some(transfer_id));
        }
        if self.transfers.len() + self.pending.len() >= MAX_TRANSFERS {
            return Outcome::reject(ErrorClass::TooManyTransfers, Some(transfer_id));
        }
        if start.size <= 0 || !valid_xet_file_id(&start.xet_file_id) || start.units.is_empty() {
            return Outcome::reject(ErrorClass::InvalidTransfer, Some(transfer_id));
        }
        if !valid_units(start.size, &start.units) {
            return Outcome::reject(ErrorClass::InvalidUnit, Some(transfer_id));
        }
        // Every unit is at least one byte of a non-overlapping assignment
        // within [0, size), so a count above the size can never be completed;
        // a first batch larger than the declared total is already over-delivery.
        if start.unit_total < start.units.len() || start.unit_total as u64 > start.size as u64 {
            return Outcome::reject(ErrorClass::InvalidUnit, Some(transfer_id));
        }
        if !valid_staging_path(&start.staging_path) {
            return Outcome::reject(ErrorClass::InvalidStagingPath, Some(transfer_id));
        }
        if !start.auth.usable() {
            return Outcome::reject(ErrorClass::InvalidAuth, Some(transfer_id));
        }
        let next_start = start.units.last().expect("units are non-empty").end + 1;
        let assigned: BTreeSet<Unit> = start.units.into_iter().collect();
        if assigned.len() == start.unit_total {
            // The whole assignment arrived at once: exactly the single-message
            // behavior, so the worker starts immediately.
            self.transfers.insert(
                transfer_id,
                TransferState {
                    xet_file_id: start.xet_file_id,
                    size: start.size,
                    assigned,
                    completed: BTreeSet::new(),
                    progress: 0,
                    staging: PathBuf::from(start.staging_path),
                    auth: start.auth,
                },
            );
        } else {
            self.pending.insert(
                transfer_id,
                PendingTransfer {
                    xet_file_id: start.xet_file_id,
                    size: start.size,
                    unit_total: start.unit_total,
                    assigned,
                    next_start,
                    staging: PathBuf::from(start.staging_path),
                    auth: start.auth,
                },
            );
        }
        Outcome::silent()
    }

    /// Appends one batch to a pending assignment. A rejected batch drops the
    /// whole pending assignment: its accumulated units are no longer a valid
    /// contract, and keeping them would let a later batch complete a wrong one.
    fn continue_transfer(&mut self, cont: ContinueTransfer) -> Outcome {
        if self.phase != Phase::Ready {
            return Outcome::fatal(ErrorClass::HandshakeRequired, None);
        }
        if !valid_transfer_id(&cont.transfer_id) {
            return Outcome::reject(ErrorClass::InvalidTransfer, None);
        }
        let transfer_id = cont.transfer_id;
        let Some(pending) = self.pending.get(&transfer_id) else {
            return Outcome::reject(ErrorClass::UnknownTransfer, Some(transfer_id));
        };
        let fits_total = pending
            .assigned
            .len()
            .checked_add(cont.units.len())
            .is_some_and(|count| count <= pending.unit_total);
        if !fits_total || !valid_unit_batch(pending.size, &cont.units, pending.next_start) {
            self.pending.remove(&transfer_id);
            return Outcome::reject(ErrorClass::InvalidUnit, Some(transfer_id));
        }
        let mut pending = self
            .pending
            .remove(&transfer_id)
            .expect("pending was just read");
        for unit in cont.units {
            pending.assigned.insert(unit);
        }
        pending.next_start = pending
            .assigned
            .last()
            .map(|unit| unit.end + 1)
            .unwrap_or(pending.next_start);
        if pending.assigned.len() == pending.unit_total {
            self.transfers.insert(transfer_id, pending.into_transfer());
        } else {
            self.pending.insert(transfer_id, pending);
        }
        Outcome::silent()
    }

    fn cancel(&mut self, cancel: Cancel) -> Outcome {
        if self.phase != Phase::Ready {
            return Outcome::fatal(ErrorClass::HandshakeRequired, None);
        }
        if !valid_transfer_id(&cancel.transfer_id) {
            return Outcome::reject(ErrorClass::InvalidTransfer, None);
        }
        // A pending assignment has no worker yet: dropping it and its auth
        // descriptor is the whole cancellation.
        if self.pending.remove(&cancel.transfer_id).is_none()
            && self.transfers.remove(&cancel.transfer_id).is_none()
        {
            return Outcome::reject(ErrorClass::UnknownTransfer, Some(cancel.transfer_id));
        }
        // A transfer with a running worker is cancelled by the driver, which
        // aborts its streams and waits for the worker before acknowledging.
        // Here there is no worker, so dropping the assignment and its auth
        // descriptor is the whole cancellation.
        Outcome::reject(ErrorClass::Cancelled, Some(cancel.transfer_id))
    }

    /// Removes an assignment without emitting a message. The data plane uses
    /// it when a transfer cannot be launched; the caller reports the failure.
    /// A pending assignment is removed too, so no batch state outlives its
    /// rejection.
    pub fn discard_transfer(&mut self, transfer_id: &str) -> bool {
        let removed_pending = self.pending.remove(transfer_id).is_some();
        let removed_active = self.transfers.remove(transfer_id).is_some();
        removed_pending || removed_active
    }

    fn shutdown(&mut self) -> Outcome {
        // The driver calls shutdown only after every transfer worker stopped,
        // so there is no upstream work or writer left; dropping the
        // assignments (and any pending batch state) releases their auth values.
        self.transfers.clear();
        self.pending.clear();
        Outcome {
            replies: Vec::new(),
            stop: Stop::Clean,
        }
    }

    /// Reports one assigned unit as written, synced and checkpointed.
    ///
    /// The future reconstruction driver calls this only after the unit's bytes
    /// are durable; this skeleton validates the report against the assignment.
    pub fn report_completed_unit(
        &mut self,
        transfer_id: &str,
        unit: Unit,
    ) -> Result<HelperMessage, ErrorClass> {
        if self.phase != Phase::Ready {
            return Err(ErrorClass::HandshakeRequired);
        }
        let Some(transfer) = self.transfers.get_mut(transfer_id) else {
            return Err(ErrorClass::UnknownTransfer);
        };
        if !transfer.assigned.contains(&unit) {
            return Err(ErrorClass::UnitNotAssigned);
        }
        if !transfer.completed.insert(unit) {
            return Err(ErrorClass::DuplicateUnit);
        }
        Ok(HelperMessage::CompletedUnit(CompletedUnit {
            transfer_id: transfer_id.to_string(),
            start: unit.start,
            end: unit.end,
        }))
    }

    /// Reports cumulative written bytes for one active transfer.
    ///
    /// Advisory activity only: it never changes coverage and the supervisor
    /// treats its absence as a stall, never its presence as completion. The
    /// report is accepted only for an active transfer and only when it
    /// strictly advances within the expected size; a late report (the
    /// transfer already finished, failed or was cancelled) is
    /// [`ErrorClass::UnknownTransfer`] and a repeated or out-of-range value is
    /// [`ErrorClass::Protocol`].
    pub fn report_progress(
        &mut self,
        transfer_id: &str,
        bytes: u64,
    ) -> Result<HelperMessage, ErrorClass> {
        if self.phase != Phase::Ready {
            return Err(ErrorClass::HandshakeRequired);
        }
        let Some(transfer) = self.transfers.get_mut(transfer_id) else {
            return Err(ErrorClass::UnknownTransfer);
        };
        if bytes <= transfer.progress || bytes > transfer.size as u64 {
            return Err(ErrorClass::Protocol);
        }
        transfer.progress = bytes;
        Ok(HelperMessage::Progress(Progress {
            transfer_id: transfer_id.to_string(),
            bytes,
        }))
    }

    /// Finishes a transfer, succeeding only with exact coverage of every
    /// assigned unit. An incomplete transfer stays active.
    pub fn finish_transfer(&mut self, transfer_id: &str) -> Result<HelperMessage, ErrorClass> {
        if self.phase != Phase::Ready {
            return Err(ErrorClass::HandshakeRequired);
        }
        let Some(transfer) = self.transfers.get(transfer_id) else {
            return Err(ErrorClass::UnknownTransfer);
        };
        if transfer.completed != transfer.assigned {
            return Err(ErrorClass::CoverageIncomplete);
        }
        self.transfers.remove(transfer_id);
        Ok(HelperMessage::Success(Success {
            transfer_id: transfer_id.to_string(),
        }))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::protocol::{HelperMessage, parse_client_message};

    fn handshake_line(protocol: u32) -> Vec<u8> {
        format!("{{\"type\":\"handshake\",\"protocol\":{protocol}}}").into_bytes()
    }

    /// Absolute staging path on every platform. A Unix `/tmp/...` path is not
    /// absolute on Windows, where only a drive-letter or UNC path is, so the
    /// state machine would reject it as `InvalidStagingPath` there.
    fn staging_path(transfer_id: &str) -> String {
        std::env::temp_dir()
            .join(format!("hfdesk-xet-{transfer_id}.incomplete"))
            .to_string_lossy()
            .into_owned()
    }

    fn start_line(transfer_id: &str, size: i64, units: &[(i64, i64)]) -> Vec<u8> {
        start_line_with_total(transfer_id, size, units, units.len())
    }

    fn start_line_with_total(
        transfer_id: &str,
        size: i64,
        units: &[(i64, i64)],
        unit_total: usize,
    ) -> Vec<u8> {
        let units = units
            .iter()
            .map(|(start, end)| serde_json::json!({"start": start, "end": end}))
            .collect::<Vec<_>>();
        serde_json::json!({
            "type": "start_transfer",
            "transfer_id": transfer_id,
            "xet_file_id": "b".repeat(64),
            "size": size,
            "units": units,
            "unit_total": unit_total,
            "staging_path": staging_path(transfer_id),
            "auth": {
                "cas_url": "https://cas.example.test/xet",
                "access_token": format!("token-{transfer_id}"),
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

    fn send(helper: &mut Helper, line: &[u8]) -> Outcome {
        helper.handle(parse_client_message(line).expect("parse"))
    }

    fn ready() -> Helper {
        let mut helper = Helper::new();
        let outcome = send(&mut helper, &handshake_line(PROTOCOL_VERSION));
        assert_eq!(outcome.stop, Stop::Continue);
        helper
    }

    #[test]
    fn handshake_is_required_and_single() {
        let mut helper = Helper::new();
        assert_eq!(helper.phase(), Phase::AwaitingHandshake);

        let before = send(&mut helper, &start_line("t-1", 8, &[(0, 7)]));
        assert_eq!(before.stop, Stop::Protocol);
        assert!(matches!(
            before.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::HandshakeRequired,
                fatal: true,
                ..
            })]
        ));

        let mut helper = ready();
        assert_eq!(helper.phase(), Phase::Ready);
        let duplicate = send(&mut helper, &handshake_line(PROTOCOL_VERSION));
        assert_eq!(duplicate.stop, Stop::Protocol);
        assert!(matches!(
            duplicate.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::DuplicateHandshake,
                fatal: true,
                ..
            })]
        ));
    }

    #[test]
    fn version_mismatch_is_fatal() {
        let mut helper = Helper::new();
        let outcome = send(&mut helper, &handshake_line(PROTOCOL_VERSION + 1));
        assert_eq!(outcome.stop, Stop::Protocol);
        assert_eq!(helper.phase(), Phase::AwaitingHandshake);
        assert!(matches!(
            outcome.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::VersionMismatch,
                fatal: true,
                ..
            })]
        ));
    }

    #[test]
    fn started_transfer_is_held_and_cancelled() {
        let mut helper = ready();
        let started = send(&mut helper, &start_line("t-1", 16, &[(0, 7), (12, 15)]));
        assert_eq!(started.stop, Stop::Continue);
        assert!(started.replies.is_empty());
        assert_eq!(helper.active_transfers(), 1);
        let transfer = helper.transfer("t-1").expect("transfer");
        assert_eq!(transfer.size(), 16);
        assert_eq!(
            transfer.assigned_units().collect::<Vec<_>>(),
            vec![Unit { start: 0, end: 7 }, Unit { start: 12, end: 15 }]
        );

        let cancelled = send(&mut helper, br#"{"type":"cancel","transfer_id":"t-1"}"#);
        assert_eq!(cancelled.stop, Stop::Continue);
        assert_eq!(helper.active_transfers(), 0);
        assert!(matches!(
            cancelled.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::Cancelled,
                fatal: false,
                ..
            })]
        ));

        let unknown = send(&mut helper, br#"{"type":"cancel","transfer_id":"t-1"}"#);
        assert!(matches!(
            unknown.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::UnknownTransfer,
                ..
            })]
        ));
    }

    #[test]
    fn invalid_assignments_are_rejected_without_state() {
        let mut helper = ready();
        let invalid_auth = serde_json::json!({
            "type": "start_transfer",
            "transfer_id": "t-1",
            "xet_file_id": "abc",
            "size": 8,
            "units": [{"start": 0, "end": 7}],
            "unit_total": 1,
            "staging_path": staging_path("t-auth"),
            "auth": {
                "cas_url": "https://cas.example.test",
                "access_token": "",
                "expires_at": 1,
            },
        })
        .to_string()
        .into_bytes();
        let cases: &[(&[u8], ErrorClass)] = &[
            (&start_line("t-1", 16, &[(0, 7), (7, 15)]), ErrorClass::InvalidUnit),
            (&start_line("t-1", 16, &[(0, 16)]), ErrorClass::InvalidUnit),
            (&start_line("t-1", 16, &[]), ErrorClass::InvalidTransfer),
            (&start_line("t-1", 0, &[(0, 0)]), ErrorClass::InvalidTransfer),
            (
                br#"{"type":"start_transfer","transfer_id":"t-1","xet_file_id":"abc","size":8,"units":[{"start":0,"end":7}],"unit_total":1,"staging_path":"relative","auth":{"cas_url":"https://cas.example.test","access_token":"x","expires_at":1}}"#,
                ErrorClass::InvalidStagingPath,
            ),
            (&invalid_auth, ErrorClass::InvalidAuth),
        ];
        for (line, want) in cases {
            let outcome = send(&mut helper, line);
            assert_eq!(outcome.stop, Stop::Continue, "{want:?}");
            assert!(
                matches!(
                    outcome.replies.as_slice(),
                    [HelperMessage::Error(ErrorReport { class, fatal: false, .. })] if *class == *want
                ),
                "{want:?}: {:?}",
                outcome.replies
            );
        }
        assert_eq!(helper.active_transfers(), 0);

        send(&mut helper, &start_line("t-1", 8, &[(0, 7)]));
        let duplicate = send(&mut helper, &start_line("t-1", 8, &[(0, 7)]));
        assert!(matches!(
            duplicate.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::DuplicateTransfer,
                ..
            })]
        ));
    }

    #[test]
    fn completed_units_are_validated_and_coverage_is_exact() {
        let mut helper = ready();
        send(&mut helper, &start_line("t-1", 16, &[(0, 7), (12, 15)]));

        assert_eq!(
            helper.report_completed_unit("t-1", Unit { start: 8, end: 11 }),
            Err(ErrorClass::UnitNotAssigned)
        );
        assert_eq!(
            helper.finish_transfer("t-1"),
            Err(ErrorClass::CoverageIncomplete)
        );
        assert_eq!(
            helper.report_completed_unit("t-1", Unit { start: 0, end: 7 }),
            Ok(HelperMessage::CompletedUnit(CompletedUnit {
                transfer_id: "t-1".to_string(),
                start: 0,
                end: 7,
            }))
        );
        assert_eq!(
            helper.report_completed_unit("t-1", Unit { start: 0, end: 7 }),
            Err(ErrorClass::DuplicateUnit)
        );
        assert_eq!(
            helper.finish_transfer("t-1"),
            Err(ErrorClass::CoverageIncomplete)
        );
        assert_eq!(
            helper.report_completed_unit("t-1", Unit { start: 12, end: 15 }),
            Ok(HelperMessage::CompletedUnit(CompletedUnit {
                transfer_id: "t-1".to_string(),
                start: 12,
                end: 15,
            }))
        );
        assert_eq!(
            helper.finish_transfer("t-1"),
            Ok(HelperMessage::Success(Success {
                transfer_id: "t-1".to_string(),
            }))
        );
        assert_eq!(helper.active_transfers(), 0);
    }

    #[test]
    fn progress_is_validated_monotonic_and_bounded() {
        let mut helper = ready();
        assert_eq!(
            helper.report_progress("t-1", 4),
            Err(ErrorClass::UnknownTransfer)
        );
        send(&mut helper, &start_line("t-1", 16, &[(0, 7), (12, 15)]));
        assert_eq!(
            helper.report_progress("t-1", 4),
            Ok(HelperMessage::Progress(Progress {
                transfer_id: "t-1".to_string(),
                bytes: 4,
            }))
        );
        // A repeated or regressed value carries no new bytes.
        assert_eq!(helper.report_progress("t-1", 4), Err(ErrorClass::Protocol));
        assert_eq!(helper.report_progress("t-1", 2), Err(ErrorClass::Protocol));
        // Bounded by the assignment's expected size.
        assert_eq!(helper.report_progress("t-1", 17), Err(ErrorClass::Protocol));
        assert_eq!(
            helper.report_progress("t-1", 16),
            Ok(HelperMessage::Progress(Progress {
                transfer_id: "t-1".to_string(),
                bytes: 16,
            }))
        );
        // Advisory only: full progress is not coverage.
        assert_eq!(
            helper.finish_transfer("t-1"),
            Err(ErrorClass::CoverageIncomplete)
        );
        // A terminal transfer is gone, so a late report is unknown.
        for unit in [(0, 7), (12, 15)] {
            helper
                .report_completed_unit(
                    "t-1",
                    Unit {
                        start: unit.0,
                        end: unit.1,
                    },
                )
                .expect("report");
        }
        assert!(matches!(
            helper.finish_transfer("t-1"),
            Ok(HelperMessage::Success(_))
        ));
        assert_eq!(
            helper.report_progress("t-1", 16),
            Err(ErrorClass::UnknownTransfer)
        );
    }

    #[test]
    fn batched_assignment_is_held_until_the_last_batch() {
        let mut helper = ready();
        let first = send(&mut helper, &start_line_with_total("t-1", 24, &[(0, 7)], 3));
        assert_eq!(first.stop, Stop::Continue);
        assert!(first.replies.is_empty());
        // The first batch alone is not an active transfer: no worker may see
        // a partial assignment.
        assert_eq!(helper.active_transfers(), 0);
        assert_eq!(helper.pending_transfers(), 1);

        let second = send(&mut helper, &continue_line("t-1", &[(8, 15)]));
        assert!(second.replies.is_empty());
        assert_eq!(helper.active_transfers(), 0);
        assert_eq!(helper.pending_transfers(), 1);

        let last = send(&mut helper, &continue_line("t-1", &[(16, 23)]));
        assert!(last.replies.is_empty());
        assert_eq!(helper.active_transfers(), 1);
        assert_eq!(helper.pending_transfers(), 0);
        let transfer = helper.transfer("t-1").expect("transfer");
        assert_eq!(
            transfer.assigned_units().collect::<Vec<_>>(),
            vec![
                Unit { start: 0, end: 7 },
                Unit { start: 8, end: 15 },
                Unit { start: 16, end: 23 },
            ]
        );
        // The completed assignment goes through the ordinary exact-coverage
        // path.
        for unit in [(0, 7), (8, 15), (16, 23)] {
            helper
                .report_completed_unit(
                    "t-1",
                    Unit {
                        start: unit.0,
                        end: unit.1,
                    },
                )
                .expect("report");
        }
        assert!(matches!(
            helper.finish_transfer("t-1"),
            Ok(HelperMessage::Success(_))
        ));
    }

    #[test]
    fn a_rejected_continuation_drops_the_pending_assignment() {
        // Overlapping with the accumulated units.
        let mut helper = ready();
        send(&mut helper, &start_line_with_total("t-1", 24, &[(0, 7)], 2));
        let overlap = send(&mut helper, &continue_line("t-1", &[(7, 15)]));
        assert!(matches!(
            overlap.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::InvalidUnit,
                ..
            })]
        ));
        assert_eq!(helper.pending_transfers(), 0);
        let after = send(&mut helper, &continue_line("t-1", &[(16, 23)]));
        assert!(matches!(
            after.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::UnknownTransfer,
                ..
            })]
        ));

        // More units than the declared total.
        let mut helper = ready();
        send(&mut helper, &start_line_with_total("t-1", 24, &[(0, 7)], 2));
        let over = send(&mut helper, &continue_line("t-1", &[(8, 15), (16, 23)]));
        assert!(matches!(
            over.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::InvalidUnit,
                ..
            })]
        ));
        assert_eq!(helper.pending_transfers(), 0);

        // A continuation after the assignment completed has nothing to join.
        let mut helper = ready();
        send(&mut helper, &start_line("t-1", 16, &[(0, 7)]));
        let extra = send(&mut helper, &continue_line("t-1", &[(8, 15)]));
        assert!(matches!(
            extra.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::UnknownTransfer,
                ..
            })]
        ));
        assert_eq!(helper.active_transfers(), 1);
    }

    #[test]
    fn unit_total_is_validated_with_the_assignment() {
        for (units, total) in [
            (&[(0, 7), (8, 15)][..], 1), // fewer than the first batch
            (&[(0, 7)][..], 17),         // more units than the size can hold
        ] {
            let mut helper = ready();
            let outcome = send(&mut helper, &start_line_with_total("t-1", 16, units, total));
            assert!(
                matches!(
                    outcome.replies.as_slice(),
                    [HelperMessage::Error(ErrorReport {
                        class: ErrorClass::InvalidUnit,
                        ..
                    })]
                ),
                "{units:?}/{total}: {:?}",
                outcome.replies
            );
            assert_eq!(helper.pending_transfers() + helper.active_transfers(), 0);
        }
    }

    #[test]
    fn cancel_and_shutdown_drop_pending_assignments() {
        let mut helper = ready();
        send(&mut helper, &start_line_with_total("t-1", 16, &[(0, 7)], 2));
        let cancelled = send(&mut helper, br#"{"type":"cancel","transfer_id":"t-1"}"#);
        assert!(matches!(
            cancelled.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::Cancelled,
                ..
            })]
        ));
        assert_eq!(helper.pending_transfers(), 0);

        send(&mut helper, &start_line_with_total("t-2", 16, &[(0, 7)], 2));
        assert_eq!(helper.pending_transfers(), 1);
        let shutdown = send(&mut helper, br#"{"type":"shutdown"}"#);
        assert_eq!(shutdown.stop, Stop::Clean);
        assert_eq!(helper.pending_transfers(), 0);
    }

    #[test]
    fn pending_assignments_count_toward_capacity_and_reject_duplicates() {
        let mut helper = ready();
        for i in 0..MAX_TRANSFERS {
            let id = format!("t-{i}");
            send(&mut helper, &start_line_with_total(&id, 16, &[(0, 7)], 2));
        }
        assert_eq!(helper.pending_transfers(), MAX_TRANSFERS);
        let over = send(
            &mut helper,
            &start_line_with_total("t-over", 16, &[(0, 7)], 2),
        );
        assert!(matches!(
            over.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::TooManyTransfers,
                ..
            })]
        ));
        let duplicate = send(&mut helper, &start_line_with_total("t-0", 16, &[(0, 7)], 2));
        assert!(matches!(
            duplicate.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::DuplicateTransfer,
                ..
            })]
        ));
    }

    #[test]
    fn a_huge_assignment_accumulates_batch_by_batch() {
        // Thousands of units arrive in bounded batches; the accumulated
        // assignment is exactly the delivered sequence.
        const UNITS: usize = 5000;
        let size = (UNITS * 4) as i64;
        let mut helper = ready();
        let batch = |i: usize| -> (i64, i64) { ((i * 4) as i64, (i * 4 + 3) as i64) };
        send(
            &mut helper,
            &start_line_with_total("t-1", size, &[batch(0)], UNITS),
        );
        for i in 1..UNITS {
            let outcome = send(&mut helper, &continue_line("t-1", &[batch(i)]));
            assert!(
                outcome.replies.is_empty(),
                "batch {i}: {:?}",
                outcome.replies
            );
        }
        assert_eq!(helper.pending_transfers(), 0);
        let transfer = helper.transfer("t-1").expect("transfer");
        let assigned: Vec<Unit> = transfer.assigned_units().collect();
        assert_eq!(assigned.len(), UNITS);
        assert_eq!(assigned.first(), Some(&Unit { start: 0, end: 3 }));
        assert_eq!(
            assigned.last(),
            Some(&Unit {
                start: batch(UNITS - 1).0,
                end: batch(UNITS - 1).1,
            })
        );
    }

    #[test]
    fn shutdown_stops_and_drops_transfers() {
        let mut helper = ready();
        send(&mut helper, &start_line("t-1", 8, &[(0, 7)]));
        let outcome = send(&mut helper, br#"{"type":"shutdown"}"#);
        assert_eq!(outcome.stop, Stop::Clean);
        assert!(outcome.replies.is_empty());
        assert_eq!(helper.active_transfers(), 0);
    }

    #[test]
    fn transfer_capacity_is_bounded() {
        let mut helper = ready();
        for i in 0..MAX_TRANSFERS {
            let id = format!("t-{i}");
            let outcome = send(&mut helper, &start_line(&id, 8, &[(0, 7)]));
            assert_eq!(outcome.stop, Stop::Continue);
        }
        let over = send(&mut helper, &start_line("t-over", 8, &[(0, 7)]));
        assert!(matches!(
            over.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::TooManyTransfers,
                ..
            })]
        ));
        assert_eq!(helper.active_transfers(), MAX_TRANSFERS);
    }
}
