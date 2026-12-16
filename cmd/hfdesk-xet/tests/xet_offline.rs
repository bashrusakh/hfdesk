// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//! Offline end-to-end check of the helper data plane against the upstream
//! filesystem CAS (`local://`).
//!
//! A deterministic multi-MiB payload is seeded through the official high-level
//! upload API, a nonzero unaligned subset of units is assigned (one unit is
//! already covered and must stay untouched), and the real helper process
//! reconstructs it into a preallocated staging file over the JSON-lines
//! protocol. The test verifies exact bytes at absolute offsets, that the
//! completed-unit set equals the assignment, and that success comes only after
//! exact coverage.
//!
//! The test is fully offline: `local://` is a filesystem CAS and the helper
//! child gets scratch `HOME`/`XDG_CACHE_HOME`/`HF_HOME`/`HF_XET_CACHE` so it
//! cannot read or write the invoking user's Xet cache.

use std::collections::BTreeSet;
use std::io::{BufRead, BufReader, Write};
use std::path::PathBuf;
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use xet::xet_session::{Sha256Policy, XetFileInfo, XetSessionBuilder};

const SYNTHETIC_TOKEN: &str = "hf_synthetic_TOKEN_do_not_leak_0123456789";

/// One scratch directory removed on drop.
struct Scratch(PathBuf);

impl Scratch {
    fn new(tag: &str) -> Self {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let path = std::env::temp_dir().join(format!(
            "hfdesk-xet-offline-{tag}-{}-{}",
            std::process::id(),
            COUNTER.fetch_add(1, Ordering::Relaxed)
        ));
        std::fs::create_dir_all(&path).expect("scratch dir");
        Self(path)
    }

    fn path(&self, name: &str) -> PathBuf {
        self.0.join(name)
    }
}

impl Drop for Scratch {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

/// Deterministic, incompressible-looking payload.
fn deterministic_bytes(len: usize, mut seed: u64) -> Vec<u8> {
    let mut out = Vec::with_capacity(len + 8);
    while out.len() < len {
        seed ^= seed << 13;
        seed ^= seed >> 7;
        seed ^= seed << 17;
        out.extend_from_slice(&seed.to_le_bytes());
    }
    out.truncate(len);
    out
}

/// Uploads `data` into a fresh `local://` CAS and returns its URL and identity.
fn seed_cas(scratch: &Scratch, data: &[u8]) -> (String, XetFileInfo) {
    let cas_url = format!("local://{}", scratch.path("cas").display());
    let session = XetSessionBuilder::new()
        .with_cache_dir(scratch.path("seed-cache"))
        .build()
        .expect("seed session");
    let commit = session
        .new_upload_commit()
        .expect("upload commit")
        .with_endpoint(&cas_url)
        .build_blocking()
        .expect("build upload commit");
    let _handle = commit
        .upload_bytes_blocking(
            data.to_vec(),
            Sha256Policy::Compute,
            Some("payload.bin".into()),
        )
        .expect("upload payload");
    let report = commit.commit_blocking().expect("commit upload");
    let info = report
        .uploads
        .into_values()
        .next()
        .expect("one uploaded file")
        .xet_info;
    (cas_url, info)
}

/// Child helper process with framed line I/O.
struct Helper {
    child: Child,
    stdin: ChildStdin,
    lines: std::sync::mpsc::Receiver<String>,
}

impl Helper {
    fn spawn(scratch: &Scratch) -> Self {
        for dir in ["home", "xdg", "hf", "xet-cache"] {
            std::fs::create_dir_all(scratch.path(dir)).expect("child env dir");
        }
        let mut command = Command::new(env!("CARGO_BIN_EXE_hfdesk-xet"));
        command
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .env("HOME", scratch.path("home"))
            .env("XDG_CACHE_HOME", scratch.path("xdg"))
            .env("HF_HOME", scratch.path("hf"))
            .env("HF_XET_CACHE", scratch.path("xet-cache"));
        let mut child = command.spawn().expect("spawn helper");
        let stdin = child.stdin.take().expect("helper stdin");
        let stdout = BufReader::new(child.stdout.take().expect("helper stdout"));
        // Read lines on a thread so every wait is bounded.
        let (sender, lines) = std::sync::mpsc::channel();
        std::thread::spawn(move || {
            for line in stdout.lines() {
                let Ok(line) = line else { return };
                if sender.send(line).is_err() {
                    return;
                }
            }
        });
        Self {
            child,
            stdin,
            lines,
        }
    }

    fn send(&mut self, line: &str) {
        writeln!(self.stdin, "{line}").expect("write control line");
        self.stdin.flush().expect("flush control line");
    }

    fn read(&mut self) -> Value {
        self.read_or_timeout(Duration::from_secs(120))
    }

    fn read_or_timeout(&mut self, timeout: Duration) -> Value {
        let line = self
            .lines
            .recv_timeout(timeout)
            .expect("helper line within the time bound");
        assert!(
            !line.contains(SYNTHETIC_TOKEN),
            "the helper leaked the auth token: {line}"
        );
        serde_json::from_str(&line).expect("helper line is JSON")
    }

    fn handshake(&mut self) {
        assert_eq!(self.read()["type"], "hello");
        self.send(&format!(
            r#"{{"type":"handshake","protocol":{}}}"#,
            hfdesk_xet::protocol::PROTOCOL_VERSION
        ));
        assert_eq!(self.read()["type"], "handshake_ok");
    }

    /// Reads messages until one has the given type.
    fn read_until(&mut self, kind: &str) -> Vec<Value> {
        let mut messages = Vec::new();
        loop {
            let message = self.read();
            let message_kind = message["type"].as_str().unwrap_or("").to_string();
            messages.push(message);
            if message_kind == kind {
                return messages;
            }
            assert!(
                message_kind != "error",
                "unexpected error instead of {kind}: {messages:?}"
            );
        }
    }

    /// Sends shutdown and requires a clean exit within the bound.
    fn shutdown(mut self) {
        self.send(r#"{"type":"shutdown"}"#);
        let deadline = Instant::now() + Duration::from_secs(60);
        loop {
            if let Some(status) = self.child.try_wait().expect("try_wait") {
                assert!(status.success(), "helper exited with {status}");
                return;
            }
            if Instant::now() > deadline {
                let _ = self.child.kill();
                panic!("helper did not exit after shutdown");
            }
            std::thread::sleep(Duration::from_millis(10));
        }
    }
}

fn start_transfer(
    transfer_id: &str,
    hash: &str,
    size: i64,
    units: &[(i64, i64)],
    staging: &std::path::Path,
    cas_url: &str,
) -> String {
    json!({
        "type": "start_transfer",
        "transfer_id": transfer_id,
        "xet_file_id": hash,
        "size": size,
        "units": units
            .iter()
            .map(|(start, end)| json!({"start": start, "end": end}))
            .collect::<Vec<_>>(),
        "unit_total": units.len(),
        "staging_path": staging.to_str().expect("UTF-8 staging path"),
        "auth": {
            "cas_url": cas_url,
            "access_token": SYNTHETIC_TOKEN,
            "expires_at": 9_999_999_999u64,
        },
    })
    .to_string()
}

/// Assigned units start at a nonzero, chunk-unaligned offset; the first unit
/// is already covered and must not be requested.
fn tiling(size: i64) -> (Vec<(i64, i64)>, (i64, i64)) {
    let covered = (0, 1_000_003);
    let assigned = vec![
        (1_000_004, 2_600_001),
        (2_600_002, 4_100_000),
        (4_100_001, 5_400_777),
        (5_400_778, size - 1),
    ];
    (assigned, covered)
}

#[test]
fn assigned_units_are_reconstructed_exactly_from_a_local_cas() {
    let scratch = Scratch::new("happy");
    let data = deterministic_bytes(6 * 1024 * 1024 + 12_345, 0x0123_4567_89ab_cdef);
    let (cas_url, info) = seed_cas(&scratch, &data);
    let size = info.file_size.expect("uploaded size") as i64;
    assert_eq!(size as usize, data.len());

    let (assigned, covered) = tiling(size);
    let staging = scratch.path("payload.incomplete");
    const SENTINEL: u8 = 0xA5;
    std::fs::write(&staging, vec![SENTINEL; data.len()]).expect("preallocate staging");

    let mut helper = Helper::spawn(&scratch);
    helper.handshake();
    helper.send(&start_transfer(
        "t-offline",
        &info.hash,
        size,
        &assigned,
        &staging,
        &cas_url,
    ));

    let messages = helper.read_until("success");
    helper.shutdown();

    // Success is last and every unit report precedes it.
    let success = messages.last().expect("success message");
    assert_eq!(success["type"], "success");
    assert_eq!(success["transfer_id"], "t-offline");
    let reported: BTreeSet<(i64, i64)> = messages
        .iter()
        .filter(|message| message["type"] == "completed_unit")
        .map(|message| {
            assert_eq!(message["transfer_id"], "t-offline");
            (
                message["start"].as_i64().expect("start"),
                message["end"].as_i64().expect("end"),
            )
        })
        .collect();
    let assigned_set: BTreeSet<(i64, i64)> = assigned.iter().copied().collect();
    assert_eq!(reported, assigned_set, "{messages:?}");
    assert!(
        !reported.contains(&covered),
        "the already covered unit must not be requested"
    );

    // Exact bytes at absolute offsets; the covered unit and nothing else
    // outside the assignment was touched.
    let written = std::fs::read(&staging).expect("staging payload");
    assert_eq!(written.len(), data.len());
    for &(start, end) in &assigned {
        assert_eq!(
            &written[start as usize..=end as usize],
            &data[start as usize..=end as usize],
            "unit {start}-{end}"
        );
    }
    let (covered_start, covered_end) = covered;
    assert!(
        written[covered_start as usize..=covered_end as usize]
            .iter()
            .all(|&byte| byte == SENTINEL),
        "the covered unit was rewritten"
    );
}

#[test]
fn unknown_cancel_is_rejected_and_shutdown_is_clean() {
    let scratch = Scratch::new("cancel");
    let mut helper = Helper::spawn(&scratch);
    helper.handshake();
    helper.send(r#"{"type":"cancel","transfer_id":"t-none"}"#);
    let error = helper.read();
    assert_eq!(error["type"], "error");
    assert_eq!(error["class"], "unknown_transfer");
    assert_eq!(error["transfer_id"], "t-none");
    helper.shutdown();
}
