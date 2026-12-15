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
    AuthDescriptor, Cancel, ClientMessage, CompletedUnit, ErrorClass, ErrorReport, Handshake,
    Hello, HelperMessage, MAX_TRANSFERS, PROTOCOL_VERSION, StartTransfer, Success, Unit,
    valid_staging_path, valid_transfer_id, valid_units, valid_xet_file_id,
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

/// One helper instance: handshake phase plus bounded active transfers.
#[derive(Debug)]
pub struct Helper {
    phase: Phase,
    transfers: BTreeMap<String, TransferState>,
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
        if self.transfers.contains_key(&transfer_id) {
            return Outcome::reject(ErrorClass::DuplicateTransfer, Some(transfer_id));
        }
        if self.transfers.len() >= MAX_TRANSFERS {
            return Outcome::reject(ErrorClass::TooManyTransfers, Some(transfer_id));
        }
        if start.size <= 0 || !valid_xet_file_id(&start.xet_file_id) || start.units.is_empty() {
            return Outcome::reject(ErrorClass::InvalidTransfer, Some(transfer_id));
        }
        if !valid_units(start.size, &start.units) {
            return Outcome::reject(ErrorClass::InvalidUnit, Some(transfer_id));
        }
        if !valid_staging_path(&start.staging_path) {
            return Outcome::reject(ErrorClass::InvalidStagingPath, Some(transfer_id));
        }
        if !start.auth.usable() {
            return Outcome::reject(ErrorClass::InvalidAuth, Some(transfer_id));
        }
        self.transfers.insert(
            transfer_id,
            TransferState {
                xet_file_id: start.xet_file_id,
                size: start.size,
                assigned: start.units.into_iter().collect(),
                completed: BTreeSet::new(),
                staging: PathBuf::from(start.staging_path),
                auth: start.auth,
            },
        );
        Outcome::silent()
    }

    fn cancel(&mut self, cancel: Cancel) -> Outcome {
        if self.phase != Phase::Ready {
            return Outcome::fatal(ErrorClass::HandshakeRequired, None);
        }
        if !valid_transfer_id(&cancel.transfer_id) {
            return Outcome::reject(ErrorClass::InvalidTransfer, None);
        }
        if self.transfers.remove(&cancel.transfer_id).is_none() {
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
    pub fn discard_transfer(&mut self, transfer_id: &str) -> bool {
        self.transfers.remove(transfer_id).is_some()
    }

    fn shutdown(&mut self) -> Outcome {
        // The driver calls shutdown only after every transfer worker stopped,
        // so there is no upstream work or writer left; dropping the
        // assignments releases their auth values.
        self.transfers.clear();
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
                br#"{"type":"start_transfer","transfer_id":"t-1","xet_file_id":"abc","size":8,"units":[{"start":0,"end":7}],"staging_path":"relative","auth":{"cas_url":"https://cas.example.test","access_token":"x","expires_at":1}}"#,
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
