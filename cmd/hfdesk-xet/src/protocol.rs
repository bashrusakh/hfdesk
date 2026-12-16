// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//! Versioned control protocol between the Go supervisor and the native Xet
//! helper.
//!
//! The boundary is one JSON object per line over stdin/stdout. Every message is
//! control data only. The protocol is versioned explicitly: the helper emits
//! exactly one [`HelperMessage::Hello`] first, the client answers with exactly
//! one [`ClientMessage::Handshake`], and only then may transfers start.
//!
//! Framing is bounded by [`MAX_LINE_BYTES`]. Parsing never echoes the input
//! line: a rejected message is reported by a fixed [`ErrorClass`], so a token
//! that appeared in a malformed line cannot reach the output. Auth values are
//! held in [`Secret`], which has no serializer and a redacted `Debug`.

use std::fmt;
use std::io::{self, BufRead, Read, Write};
use std::path::Path;

use serde::{Deserialize, Deserializer, Serialize};

/// Current control-protocol version.
///
/// Version 2 delivers one transfer assignment in several bounded messages:
/// `start_transfer` carries the first unit batch and the assignment's total
/// unit count, and `continue_transfer` carries the remaining batches. Every
/// message of a transfer is validated in order and the worker starts only
/// after the last batch. Version 3 adds the `progress` heartbeat: the helper
/// reports cumulative written bytes for an active transfer so the supervisor
/// can bound a hung data plane with its stall timeout. Both messages are
/// additive to the versioned stream, so any other version is a capability
/// miss (HTTP fallback), never a partially understood assignment.
pub const PROTOCOL_VERSION: u32 = 3;

/// Maximum bytes of one JSON line, excluding its line terminator.
///
/// This bound applies to every message in both directions, including each
/// assignment batch: a large unit layout is split into several messages
/// instead of raising this limit.
pub const MAX_LINE_BYTES: usize = 64 * 1024;

/// Maximum transfer IDs the helper tracks at once.
pub const MAX_TRANSFERS: usize = 64;

/// Maximum bytes of a transfer ID.
pub const MAX_TRANSFER_ID_LEN: usize = 128;

/// Maximum bytes of a Xet file identity.
pub const MAX_XET_FILE_ID_LEN: usize = 256;

/// Maximum bytes of a staging path.
pub const MAX_STAGING_PATH_LEN: usize = 4096;

/// Maximum bytes of a CAS endpoint URL.
pub const MAX_CAS_URL_LEN: usize = 2048;

/// An auth value that must never be formatted or serialized.
///
/// There is deliberately no `Display`, no `Serialize` and no `Clone`: the only
/// way to read the value is [`Secret::expose`], which the future CAS integration
/// calls at the point of use. `Debug` is always `[redacted]`.
#[derive(PartialEq, Eq)]
pub struct Secret(String);

impl Secret {
    /// Wraps an auth value.
    pub fn new(value: impl Into<String>) -> Self {
        Self(value.into())
    }

    /// Returns the auth value for the actual CAS request. Callers must never
    /// log, format or persist the result.
    pub fn expose(&self) -> &str {
        &self.0
    }

    /// Reports whether the value is empty.
    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }
}

impl fmt::Debug for Secret {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("[redacted]")
    }
}

impl<'de> Deserialize<'de> for Secret {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        String::deserialize(deserializer).map(Self)
    }
}

/// Minimal CAS session descriptor carried by a start-transfer message.
///
/// `cas_url` is redacted in `Debug` too: a URL may embed userinfo credentials.
/// HFDesk's Go side owns endpoint/auth policy; the helper only bounds the shape.
#[derive(Deserialize)]
#[serde(rename_all = "snake_case", deny_unknown_fields)]
pub struct AuthDescriptor {
    cas_url: String,
    access_token: Secret,
    expires_at: u64,
}

impl AuthDescriptor {
    /// Builds a descriptor. Intended for tests of the protocol boundary.
    pub fn new(
        cas_url: impl Into<String>,
        access_token: impl Into<String>,
        expires_at: u64,
    ) -> Self {
        Self {
            cas_url: cas_url.into(),
            access_token: Secret::new(access_token),
            expires_at,
        }
    }

    /// Bounds the descriptor without deciding Go's auth policy.
    pub(crate) fn usable(&self) -> bool {
        valid_cas_url(&self.cas_url) && !self.access_token.is_empty() && self.expires_at > 0
    }

    /// CAS endpoint assigned by the supervisor.
    pub fn cas_url(&self) -> &str {
        &self.cas_url
    }

    /// CAS access token. Callers pass it only to the Xet session and never
    /// log, format or persist it.
    pub fn access_token(&self) -> &Secret {
        &self.access_token
    }

    /// Token expiry as a Unix timestamp in seconds.
    pub fn expires_at(&self) -> u64 {
        self.expires_at
    }
}

impl fmt::Debug for AuthDescriptor {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("AuthDescriptor")
            .field("cas_url", &"[redacted]")
            .field("access_token", &self.access_token)
            .field("expires_at", &self.expires_at)
            .finish()
    }
}

/// One absolute, inclusive output-unit range.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Unit {
    pub start: i64,
    pub end: i64,
}

impl Unit {
    /// Inclusive byte length. Callers validate the unit first.
    pub fn length(self) -> i64 {
        self.end - self.start + 1
    }

    /// Whether this is a well-formed subrange of `[0, size)`.
    pub fn valid_within(self, size: i64) -> bool {
        size > 0 && self.start >= 0 && self.end >= self.start && self.end < size
    }
}

/// Validates assigned units: non-empty, each within `[0, size)`, strictly
/// ascending and non-overlapping. Gaps are allowed: units are the complement of
/// durable coverage, not a full tiling.
pub fn valid_units(size: i64, units: &[Unit]) -> bool {
    valid_unit_batch(size, units, 0)
}

/// Validates one batch of an assignment that may arrive over several
/// messages: like [`valid_units`], but the first unit must also start at or
/// after `next_start`, the end of the units already accumulated. A batch is
/// never empty, so a continuation always makes progress.
pub fn valid_unit_batch(size: i64, units: &[Unit], next_start: i64) -> bool {
    if size <= 0 || units.is_empty() {
        return false;
    }
    let mut next = next_start;
    for unit in units {
        if !unit.valid_within(size) || unit.start < next {
            return false;
        }
        // `end < size <= i64::MAX`, so this cannot overflow.
        next = unit.end + 1;
    }
    true
}

/// Client-to-helper control messages.
#[derive(Debug, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum ClientMessage {
    Handshake(Handshake),
    StartTransfer(StartTransfer),
    ContinueTransfer(ContinueTransfer),
    Cancel(Cancel),
    Shutdown(Shutdown),
}

/// First client message: protocol agreement.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "snake_case", deny_unknown_fields)]
pub struct Handshake {
    pub protocol: u32,
    #[serde(default)]
    pub client_version: Option<String>,
}

/// Starts one transfer assignment with its first unit batch.
///
/// `unit_total` is the total number of units of the complete assignment:
/// `units` plus every later [`ContinueTransfer`] batch of the same transfer.
/// When `units.len() == unit_total` the assignment is complete in this one
/// message; otherwise the helper accumulates the batches and starts no worker
/// until the last one arrived.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "snake_case", deny_unknown_fields)]
pub struct StartTransfer {
    pub transfer_id: String,
    pub xet_file_id: String,
    pub size: i64,
    pub units: Vec<Unit>,
    pub unit_total: usize,
    pub staging_path: String,
    pub auth: AuthDescriptor,
}

/// Continues one pending transfer assignment with the next unit batch.
///
/// The units are validated against the accumulated assignment: each within
/// `[0, size)`, strictly ascending after the previous batch, never overlapping
/// it, and never exceeding the total declared by the start message.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "snake_case", deny_unknown_fields)]
pub struct ContinueTransfer {
    pub transfer_id: String,
    pub units: Vec<Unit>,
}

/// Cancels one active transfer.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "snake_case", deny_unknown_fields)]
pub struct Cancel {
    pub transfer_id: String,
}

/// Stops the helper after active transfers are abandoned.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "snake_case", deny_unknown_fields)]
pub struct Shutdown {}

/// Helper-to-client control messages.
#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum HelperMessage {
    Hello(Hello),
    HandshakeOk(HandshakeOk),
    Progress(Progress),
    CompletedUnit(CompletedUnit),
    Success(Success),
    Error(ErrorReport),
}

/// First helper message: versions and protocol agreement.
#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub struct Hello {
    pub protocol: u32,
    pub helper_version: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub hf_xet_version: Option<String>,
}

/// Handshake accepted.
#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub struct HandshakeOk {
    pub protocol: u32,
}

/// Cumulative write progress of one active transfer.
///
/// Advisory activity only: it carries no payload and no file data, and it never
/// advances the transfer's coverage. `bytes` is the cumulative number of bytes
/// the reconstruction wrote for the transfer, strictly increasing between
/// reports and never above the assignment's expected size. A supervisor uses
/// its absence to bound a hung data plane; the durable checkpoint remains the
/// only authority on completed work.
#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub struct Progress {
    pub transfer_id: String,
    pub bytes: u64,
}

/// One assigned unit finished, written and synced by the helper.
#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub struct CompletedUnit {
    pub transfer_id: String,
    pub start: i64,
    pub end: i64,
}

/// Every assigned unit of the transfer is complete.
#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub struct Success {
    pub transfer_id: String,
}

/// Classified terminal or rejectable error.
#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub struct ErrorReport {
    pub class: ErrorClass,
    pub fatal: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub transfer_id: Option<String>,
    /// True only when the helper rejected the assignment before any worker
    /// started (staging open, backend construction or worker creation): no
    /// Xet byte of that transfer was written, so the supervisor may retry the
    /// same file over HTTP. A worker that already started keeps its ordinary
    /// terminal error with this field absent.
    ///
    /// The field is additive to protocol version 1: an older supervisor
    /// ignores the unknown field and keeps the classified terminal error
    /// (never a success), while a supervisor that knows it treats the
    /// transfer as never started. A helper that predates it omits the field,
    /// which reads as `false` - the previous behavior exactly.
    #[serde(skip_serializing_if = "is_false")]
    pub pre_start: bool,
}

/// Serde predicate: omit `pre_start` for every ordinary terminal error.
fn is_false(value: &bool) -> bool {
    !*value
}

/// Fixed error vocabulary. A class is a stable, non-secret code; free-form
/// upstream text is never part of the protocol.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum ErrorClass {
    MalformedMessage,
    OversizeMessage,
    UnknownMessage,
    VersionMismatch,
    HandshakeRequired,
    DuplicateHandshake,
    InvalidTransfer,
    DuplicateTransfer,
    TooManyTransfers,
    UnknownTransfer,
    InvalidUnit,
    UnitNotAssigned,
    DuplicateUnit,
    CoverageIncomplete,
    InvalidStagingPath,
    InvalidAuth,
    Cancelled,
    /// CAS authentication or credential failure.
    Auth,
    /// Network, transport, timeout or upstream availability failure.
    Network,
    /// Reconstruction or verification failure: upstream bytes did not match
    /// the assigned unit, overlapped, or ended before exact coverage.
    Integrity,
    /// Upstream or internal protocol violation not covered by a more
    /// specific control-stream class.
    Protocol,
    /// Local staging I/O failure (write or sync).
    LocalIo,
    /// The platform cannot open the assigned staging payload safely, so no
    /// transfer is attempted rather than opening it loosely.
    Unsupported,
}

/// One framed read result.
#[derive(Debug, PartialEq, Eq)]
pub enum ReadOutcome {
    /// One line with its terminator (and a single trailing CR) removed.
    Line(Vec<u8>),
    /// Clean end of input.
    Eof,
    /// The line exceeds [`MAX_LINE_BYTES`]; the stream cannot be resynchronized
    /// safely and the caller must stop.
    Oversize,
}

/// Reads one bounded line.
///
/// At most `MAX_LINE_BYTES + 2` bytes are consumed from the reader, so a
/// malicious peer cannot make the helper allocate without bound. A final line
/// without a terminator is accepted at EOF.
pub fn read_line_bounded<R: BufRead>(reader: &mut R) -> io::Result<ReadOutcome> {
    let mut buf = Vec::new();
    let mut limited = reader.take((MAX_LINE_BYTES + 2) as u64);
    limited.read_until(b'\n', &mut buf)?;
    if buf.is_empty() {
        return Ok(ReadOutcome::Eof);
    }
    if let Some(newline) = buf.iter().position(|&b| b == b'\n') {
        let mut end = newline;
        if end > 0 && buf[end - 1] == b'\r' {
            end -= 1;
        }
        if end > MAX_LINE_BYTES {
            return Ok(ReadOutcome::Oversize);
        }
        buf.truncate(end);
        return Ok(ReadOutcome::Line(buf));
    }
    if buf.len() > MAX_LINE_BYTES {
        return Ok(ReadOutcome::Oversize);
    }
    Ok(ReadOutcome::Line(buf))
}

/// Writes one framed helper message.
///
/// The serialized form is checked against [`MAX_LINE_BYTES`] before it is
/// written, so the helper can never emit an unframeable line.
pub fn write_message<W: Write>(writer: &mut W, message: &HelperMessage) -> io::Result<()> {
    let mut line = serde_json::to_vec(message).map_err(io::Error::other)?;
    if line.len() > MAX_LINE_BYTES {
        return Err(io::Error::other("protocol message exceeds the line limit"));
    }
    line.push(b'\n');
    writer.write_all(&line)?;
    writer.flush()
}

/// Parses one client line.
///
/// The `type` discriminator is checked first so an unknown message is
/// classified as [`ErrorClass::UnknownMessage`] rather than a generic parse
/// failure. Every parse error is mapped to a fixed class; the serde error text
/// (which may quote the input) is discarded.
pub fn parse_client_message(line: &[u8]) -> Result<ClientMessage, ErrorClass> {
    let value: serde_json::Value =
        serde_json::from_slice(line).map_err(|_| ErrorClass::MalformedMessage)?;
    let kind = value
        .get("type")
        .and_then(serde_json::Value::as_str)
        .ok_or(ErrorClass::MalformedMessage)?;
    match kind {
        "handshake" | "start_transfer" | "continue_transfer" | "cancel" | "shutdown" => {}
        _ => return Err(ErrorClass::UnknownMessage),
    }
    serde_json::from_value(value).map_err(|_| ErrorClass::MalformedMessage)
}

/// Whether a transfer ID is bounded and made only of safe identifier bytes.
pub fn valid_transfer_id(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= MAX_TRANSFER_ID_LEN
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.'))
}

/// Whether a Xet file identity is bounded printable ASCII.
pub fn valid_xet_file_id(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= MAX_XET_FILE_ID_LEN
        && value.bytes().all(|b| b.is_ascii_graphic())
}

/// Whether a staging path is bounded, NUL-free and absolute. Admission and
/// containment are Go's responsibility; the helper only refuses a relative
/// path it could never have been assigned.
pub fn valid_staging_path(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= MAX_STAGING_PATH_LEN
        && !value.contains('\0')
        && Path::new(value).is_absolute()
}

/// Whether a CAS URL is bounded http(s) - or the filesystem `local://` CAS
/// used by offline tests and embedded runs - without whitespace or control
/// bytes.
fn valid_cas_url(value: &str) -> bool {
    if value.is_empty()
        || value.len() > MAX_CAS_URL_LEN
        || value.chars().any(|c| c.is_control() || c.is_whitespace())
    {
        return false;
    }
    if value.starts_with("http://") || value.starts_with("https://") {
        return true;
    }
    // `local://` addresses a directory; the empty address is not a CAS.
    value.starts_with("local://") && value.len() > "local://".len()
}

/// The `hf-xet` version resolved in the committed lockfile.
///
/// Reported in the handshake so the supervisor can diagnose a stale or
/// mismatched helper build. Parsed from `Cargo.lock` instead of duplicating the
/// pin as a second constant.
pub fn hf_xet_version() -> Option<&'static str> {
    const LOCK: &str = include_str!("../Cargo.lock");
    let mut in_hf_xet = false;
    for line in LOCK.lines() {
        let line = line.trim();
        if line == "[[package]]" {
            in_hf_xet = false;
        } else if in_hf_xet && line.starts_with("version = ") {
            return line
                .strip_prefix("version = \"")
                .and_then(|rest| rest.strip_suffix('"'));
        } else if line == "name = \"hf-xet\"" {
            in_hf_xet = true;
        }
    }
    None
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    const SYNTHETIC_TOKEN: &str = "hf_synthetic_TOKEN_do_not_leak_0123456789";

    /// Absolute staging path on every platform. A Unix `/tmp/...` path is not
    /// absolute on Windows, where only a drive-letter or UNC path is, so
    /// `valid_staging_path` would reject it there.
    fn absolute_staging_path(name: &str) -> String {
        std::env::temp_dir()
            .join(format!("hfdesk-xet-{name}"))
            .to_string_lossy()
            .into_owned()
    }

    fn start_transfer_line(token: &str) -> String {
        serde_json::json!({
            "type": "start_transfer",
            "transfer_id": "t-1",
            "xet_file_id": "a".repeat(64),
            "size": 16,
            "units": [{"start": 0, "end": 7}, {"start": 12, "end": 15}],
            "unit_total": 2,
            "staging_path": absolute_staging_path("staging.incomplete"),
            "auth": {
                "cas_url": "https://cas.example.test/xet",
                "access_token": token,
                "expires_at": 1700000000u64,
            },
        })
        .to_string()
    }

    #[test]
    fn helper_messages_round_trip_as_json_lines() {
        let messages = [
            HelperMessage::Hello(Hello {
                protocol: PROTOCOL_VERSION,
                helper_version: "0.1.0".to_string(),
                hf_xet_version: hf_xet_version().map(str::to_string),
            }),
            HelperMessage::HandshakeOk(HandshakeOk {
                protocol: PROTOCOL_VERSION,
            }),
            HelperMessage::Progress(Progress {
                transfer_id: "t-1".to_string(),
                bytes: 1234,
            }),
            HelperMessage::CompletedUnit(CompletedUnit {
                transfer_id: "t-1".to_string(),
                start: 0,
                end: 7,
            }),
            HelperMessage::Success(Success {
                transfer_id: "t-1".to_string(),
            }),
            HelperMessage::Error(ErrorReport {
                class: ErrorClass::Cancelled,
                fatal: false,
                transfer_id: Some("t-1".to_string()),
                pre_start: false,
            }),
        ];
        for message in messages {
            let mut out = Vec::new();
            write_message(&mut out, &message).expect("write");
            assert!(out.ends_with(b"\n"));
            let parsed: serde_json::Value = serde_json::from_slice(&out).expect("valid JSON");
            assert!(parsed.get("type").and_then(|v| v.as_str()).is_some());
            // The framed form is exactly the unframed serialization plus \n.
            let mut expected = serde_json::to_vec(&message).expect("serialize");
            expected.push(b'\n');
            assert_eq!(out, expected);
        }
    }

    #[test]
    fn client_messages_parse() {
        let handshake = format!(
            r#"{{"type":"handshake","protocol":{},"client_version":"0.1.0"}}"#,
            PROTOCOL_VERSION
        );
        match parse_client_message(handshake.as_bytes()) {
            Ok(ClientMessage::Handshake(h)) => assert_eq!(h.protocol, PROTOCOL_VERSION),
            other => panic!("unexpected {other:?}"),
        }
        match parse_client_message(start_transfer_line(SYNTHETIC_TOKEN).as_bytes()) {
            Ok(ClientMessage::StartTransfer(s)) => {
                assert_eq!(s.transfer_id, "t-1");
                assert_eq!(s.size, 16);
                assert_eq!(s.units.len(), 2);
                assert_eq!(s.unit_total, 2);
            }
            other => panic!("unexpected {other:?}"),
        }
        // A continuation carries only the transfer and its next batch.
        match parse_client_message(
            br#"{"type":"continue_transfer","transfer_id":"t-1","units":[{"start":8,"end":11}]}"#,
        ) {
            Ok(ClientMessage::ContinueTransfer(c)) => {
                assert_eq!(c.transfer_id, "t-1");
                assert_eq!(c.units, vec![Unit { start: 8, end: 11 }]);
            }
            other => panic!("unexpected {other:?}"),
        }
        assert!(matches!(
            parse_client_message(br#"{"type":"cancel","transfer_id":"t-1"}"#),
            Ok(ClientMessage::Cancel(_))
        ));
        assert!(matches!(
            parse_client_message(br#"{"type":"shutdown"}"#),
            Ok(ClientMessage::Shutdown(_))
        ));
    }

    #[test]
    fn malformed_lines_are_classified_without_echo() {
        for line in [
            &b""[..],
            b"not json",
            b"[]",
            b"{}",
            br#"{"type":1}"#,
            br#"{"type":"handshake","protocol":"one"}"#,
            br#"{"type":"start_transfer","transfer_id":"t-1"}"#,
        ] {
            assert!(
                matches!(
                    parse_client_message(line),
                    Err(ErrorClass::MalformedMessage)
                ),
                "line {line:?}"
            );
        }
    }

    #[test]
    fn unknown_message_type_is_classified() {
        assert!(matches!(
            parse_client_message(br#"{"type":"future_message","x":1}"#),
            Err(ErrorClass::UnknownMessage)
        ));
    }

    #[test]
    fn oversize_line_is_rejected_and_normal_lines_still_read() {
        let mut reader = Cursor::new(vec![b'a'; MAX_LINE_BYTES + 1]);
        assert_eq!(
            read_line_bounded(&mut reader).unwrap(),
            ReadOutcome::Oversize
        );

        let mut exact = Cursor::new(vec![b'b'; MAX_LINE_BYTES]);
        assert_eq!(
            read_line_bounded(&mut exact).unwrap(),
            ReadOutcome::Line(vec![b'b'; MAX_LINE_BYTES])
        );

        let mut two = Cursor::new(b"first\nsecond\r\n".to_vec());
        assert_eq!(
            read_line_bounded(&mut two).unwrap(),
            ReadOutcome::Line(b"first".to_vec())
        );
        assert_eq!(
            read_line_bounded(&mut two).unwrap(),
            ReadOutcome::Line(b"second".to_vec())
        );
        assert_eq!(read_line_bounded(&mut two).unwrap(), ReadOutcome::Eof);
    }

    #[test]
    fn units_are_bounded_ascending_and_non_overlapping() {
        let size = 32;
        assert!(valid_units(size, &[Unit { start: 0, end: 7 }]));
        assert!(valid_units(
            size,
            &[Unit { start: 0, end: 7 }, Unit { start: 12, end: 15 }]
        ));
        // Empty, out of bounds, reversed, overlapping and duplicated.
        assert!(!valid_units(size, &[]));
        assert!(!valid_units(size, &[Unit { start: 0, end: 32 }]));
        assert!(!valid_units(size, &[Unit { start: 5, end: 4 }]));
        assert!(!valid_units(
            size,
            &[Unit { start: 0, end: 7 }, Unit { start: 7, end: 15 }]
        ));
        assert!(!valid_units(
            size,
            &[Unit { start: 0, end: 7 }, Unit { start: 0, end: 7 }]
        ));
        assert!(!valid_units(0, &[Unit { start: 0, end: 0 }]));
        assert!(!valid_units(-1, &[Unit { start: 0, end: 0 }]));

        // A continuation batch must stay after the units already accumulated
        // (gaps are fine) and is never empty.
        assert!(valid_unit_batch(size, &[Unit { start: 12, end: 15 }], 8));
        assert!(valid_unit_batch(size, &[Unit { start: 8, end: 11 }], 8));
        assert!(!valid_unit_batch(size, &[Unit { start: 7, end: 11 }], 8));
        assert!(!valid_unit_batch(size, &[], 8));
        assert!(!valid_unit_batch(size, &[Unit { start: 8, end: 32 }], 8));
    }

    #[test]
    fn transfer_ids_paths_and_file_ids_are_bounded() {
        assert!(valid_transfer_id("t-1_a.b"));
        assert!(!valid_transfer_id(""));
        assert!(!valid_transfer_id("has space"));
        assert!(!valid_transfer_id(&"x".repeat(MAX_TRANSFER_ID_LEN + 1)));

        assert!(valid_staging_path(&absolute_staging_path("x.incomplete")));
        assert!(!valid_staging_path("relative/x.incomplete"));
        assert!(!valid_staging_path(""));
        assert!(!valid_staging_path(&format!(
            "{}\0y",
            absolute_staging_path("x")
        )));

        assert!(valid_xet_file_id(&"a".repeat(64)));
        assert!(!valid_xet_file_id(""));
        assert!(!valid_xet_file_id("with space"));
    }

    #[test]
    fn auth_values_are_redacted_by_construction() {
        let line = start_transfer_line(SYNTHETIC_TOKEN);
        let message = parse_client_message(line.as_bytes()).expect("parse");
        let debug = format!("{message:?}");
        assert!(!debug.contains(SYNTHETIC_TOKEN), "{debug}");
        assert!(debug.contains("[redacted]"));

        let auth = AuthDescriptor::new("https://cas.example.test/xet", SYNTHETIC_TOKEN, 1);
        let auth_debug = format!("{auth:?}");
        assert!(!auth_debug.contains(SYNTHETIC_TOKEN), "{auth_debug}");
        assert!(!auth_debug.contains("cas.example.test"), "{auth_debug}");
        assert!(auth_debug.contains("[redacted]"));

        // A rejected start-transfer carrying the token still produces no
        // token-bearing output.
        let bad = line.replace("\"end\":15", "\"end\":99");
        let message = parse_client_message(bad.as_bytes()).expect("parse");
        let mut helper = crate::state::Helper::new();
        let handshake = format!(r#"{{"type":"handshake","protocol":{PROTOCOL_VERSION}}}"#);
        helper.handle(parse_client_message(handshake.as_bytes()).expect("handshake"));
        let outcome = helper.handle(message);
        assert!(matches!(
            outcome.replies.as_slice(),
            [HelperMessage::Error(ErrorReport {
                class: ErrorClass::InvalidUnit,
                ..
            })]
        ));
        let rendered = format!(
            "{:?}",
            outcome
                .replies
                .iter()
                .map(|reply| serde_json::to_string(reply).expect("serialize"))
                .collect::<Vec<_>>()
        );
        assert!(!rendered.contains(SYNTHETIC_TOKEN), "{rendered}");
    }

    #[test]
    fn cas_url_accepts_http_and_local_filesystem_endpoints() {
        for url in [
            "https://cas.example.test/xet",
            "http://127.0.0.1:8080/token",
            "local:///tmp/cas",
        ] {
            assert!(
                AuthDescriptor::new(url, "token", 1).usable(),
                "expected usable CAS URL {url}"
            );
        }
        for url in [
            "",
            "ftp://cas.example.test",
            // No address at all.
            "local://",
            "file:///tmp/cas",
            "https://cas example.test",
            "https://cas.example.test/\u{7f}",
        ] {
            assert!(
                !AuthDescriptor::new(url, "token", 1).usable(),
                "expected rejected CAS URL {url:?}"
            );
        }
        // Empty token and zero expiry stay invalid regardless of the URL.
        assert!(!AuthDescriptor::new("local:///tmp/cas", "", 1).usable());
        assert!(!AuthDescriptor::new("local:///tmp/cas", "token", 0).usable());
    }

    #[test]
    fn transfer_error_classes_have_stable_wire_names() {
        let cases = [
            (ErrorClass::Auth, "auth"),
            (ErrorClass::Network, "network"),
            (ErrorClass::Integrity, "integrity"),
            (ErrorClass::Protocol, "protocol"),
            (ErrorClass::LocalIo, "local_io"),
            (ErrorClass::Unsupported, "unsupported"),
            (ErrorClass::Cancelled, "cancelled"),
        ];
        for (class, want) in cases {
            assert_eq!(serde_json::to_value(class).expect("serialize"), want);
        }
    }

    #[test]
    fn progress_carries_only_its_identity_and_count() {
        let message = HelperMessage::Progress(Progress {
            transfer_id: "t-1".to_string(),
            bytes: 4096,
        });
        let value = serde_json::to_value(&message).expect("serialize");
        let object = value.as_object().expect("object");
        let mut keys: Vec<&str> = object.keys().map(String::as_str).collect();
        keys.sort_unstable();
        // Control data only: no payload, no file path, no auth.
        assert_eq!(keys, ["bytes", "transfer_id", "type"]);
        assert_eq!(object["type"], serde_json::json!("progress"));
        assert_eq!(object["transfer_id"], serde_json::json!("t-1"));
        assert_eq!(object["bytes"], serde_json::json!(4096));
    }

    #[test]
    fn pre_start_is_additive_and_omitted_for_terminal_errors() {
        let report = |pre_start| {
            serde_json::to_value(HelperMessage::Error(ErrorReport {
                class: ErrorClass::Unsupported,
                fatal: false,
                transfer_id: Some("t-1".to_string()),
                pre_start,
            }))
            .expect("serialize")
        };
        // A terminal error keeps the exact version-1 shape: no new field.
        let terminal = report(false);
        assert!(terminal.get("pre_start").is_none(), "{terminal}");
        // A pre-start rejection carries the flag beside the unchanged class
        // and transfer id, so an older supervisor still sees a normal error.
        let pre_start = report(true);
        assert_eq!(pre_start["pre_start"], serde_json::json!(true));
        assert_eq!(pre_start["class"], serde_json::json!("unsupported"));
        assert_eq!(pre_start["transfer_id"], serde_json::json!("t-1"));
        assert_eq!(pre_start["fatal"], serde_json::json!(false));
    }

    #[test]
    fn handshake_reports_the_locked_hf_xet_version() {
        let version = hf_xet_version().expect("Cargo.lock pins hf-xet");
        assert!(!version.is_empty());
        let manifest: &str = include_str!("../Cargo.toml");
        assert!(
            manifest.contains(&format!("\"={version}\"")),
            "Cargo.toml does not pin hf-xet {version}"
        );
    }
}
