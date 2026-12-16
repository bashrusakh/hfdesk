// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//! Process-level checks of the stdio boundary: framing, exit codes, staging
//! validation and the guarantee that an auth value never appears in helper
//! output.

use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicU64, Ordering};

use hfdesk_xet::protocol::MAX_LINE_BYTES;
use serde_json::Value;

const SYNTHETIC_TOKEN: &str = "hf_synthetic_TOKEN_do_not_leak_0123456789";

fn run_helper(input: &[u8]) -> (i32, String) {
    let mut child = Command::new(env!("CARGO_BIN_EXE_hfdesk-xet"))
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .expect("spawn helper");
    child
        .stdin
        .take()
        .expect("stdin")
        .write_all(input)
        .expect("write helper input");
    let output = child.wait_with_output().expect("wait for helper");
    (
        output.status.code().unwrap_or(-1),
        String::from_utf8(output.stdout).expect("helper stdout is UTF-8"),
    )
}

fn lines(stdout: &str) -> Vec<Value> {
    stdout
        .lines()
        .map(|line| serde_json::from_str(line).expect("helper line is JSON"))
        .collect()
}

fn handshake(protocol: u32) -> String {
    format!("{{\"type\":\"handshake\",\"protocol\":{protocol}}}\n")
}

/// One scratch directory removed on drop.
struct Scratch(PathBuf);

impl Scratch {
    fn new(tag: &str) -> Self {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let path = std::env::temp_dir().join(format!(
            "hfdesk-xet-stdio-{tag}-{}-{}",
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

fn start_transfer(staging: &Path, size: i64) -> String {
    // Built with serde_json rather than format! so a Windows staging path
    // (with backslashes) stays one valid JSON string.
    format!(
        "{}\n",
        serde_json::json!({
            "type": "start_transfer",
            "transfer_id": "t-1",
            "xet_file_id": "c".repeat(64),
            "size": size,
            "units": [{"start": 0, "end": 7}],
            "unit_total": 1,
            "staging_path": staging.to_string_lossy(),
            "auth": {
                "cas_url": "https://cas.example.test/xet",
                "access_token": SYNTHETIC_TOKEN,
                "expires_at": 1700000000u64,
            },
        })
    )
}

#[test]
fn handshake_rejected_start_cancel_shutdown_never_echoes_the_token() {
    let scratch = Scratch::new("redaction");
    let missing = scratch.path("missing.incomplete");
    let input = format!(
        "{handshake}{start}{cancel}{shutdown}",
        handshake = handshake(hfdesk_xet::protocol::PROTOCOL_VERSION),
        start = start_transfer(&missing, 8),
        cancel = "{\"type\":\"cancel\",\"transfer_id\":\"t-1\"}\n",
        shutdown = "{\"type\":\"shutdown\"}\n",
    );
    let (code, stdout) = run_helper(input.as_bytes());
    assert_eq!(code, 0, "{stdout}");
    assert!(!stdout.contains(SYNTHETIC_TOKEN), "{stdout}");

    let messages = lines(&stdout);
    assert_eq!(messages[0]["type"], "hello");
    assert_eq!(
        messages[0]["protocol"],
        hfdesk_xet::protocol::PROTOCOL_VERSION
    );
    assert!(messages[0]["hf_xet_version"].is_string());
    assert_eq!(messages[1]["type"], "handshake_ok");
    // The staging path does not exist: the assignment is refused, and the
    // refusal carries neither the token nor any upstream text.
    assert_eq!(messages[2]["type"], "error");
    assert_eq!(messages[2]["class"], "invalid_staging_path");
    assert_eq!(messages[2]["transfer_id"], "t-1");
    // The refused assignment left no transfer to cancel.
    assert_eq!(messages[3]["type"], "error");
    assert_eq!(messages[3]["class"], "unknown_transfer");
    assert_eq!(messages.len(), 4);
}

#[test]
fn staging_must_be_an_exact_regular_file() {
    let scratch = Scratch::new("staging");
    let wrong_size = scratch.path("wrong.incomplete");
    std::fs::write(&wrong_size, vec![0u8; 4]).expect("wrong-size file");

    let absent = scratch.path("absent.incomplete");
    let cases = [
        // Declared size disagrees with the payload.
        (wrong_size.clone(), 8),
        // A directory is not a regular file.
        (scratch.0.clone(), 8),
        // A missing path is never created.
        (absent.clone(), 8),
    ];
    for (path, size) in cases {
        let input = format!(
            "{handshake}{start}{shutdown}",
            handshake = handshake(hfdesk_xet::protocol::PROTOCOL_VERSION),
            start = start_transfer(&path, size),
            shutdown = "{\"type\":\"shutdown\"}\n",
        );
        let (code, stdout) = run_helper(input.as_bytes());
        assert_eq!(code, 0, "{stdout}");
        let messages = lines(&stdout);
        assert_eq!(
            messages[2]["class"], "invalid_staging_path",
            "{path:?}: {stdout}"
        );
    }
    // The helper neither created the missing path nor resized the existing
    // payload: the open has no create/truncate.
    assert!(
        !absent.exists(),
        "the helper created a missing staging path"
    );
    assert_eq!(
        std::fs::metadata(&wrong_size)
            .expect("wrong-size file")
            .len(),
        4
    );
}

#[cfg(unix)]
#[test]
fn staging_symlink_is_refused() {
    let scratch = Scratch::new("symlink");
    let target = scratch.path("target.incomplete");
    std::fs::write(&target, vec![0u8; 8]).expect("target");
    let link = scratch.path("link.incomplete");
    std::os::unix::fs::symlink(&target, &link).expect("symlink");

    let input = format!(
        "{handshake}{start}{shutdown}",
        handshake = handshake(hfdesk_xet::protocol::PROTOCOL_VERSION),
        start = start_transfer(&link, 8),
        shutdown = "{\"type\":\"shutdown\"}\n",
    );
    let (code, stdout) = run_helper(input.as_bytes());
    assert_eq!(code, 0, "{stdout}");
    assert_eq!(lines(&stdout)[2]["class"], "invalid_staging_path");
}

#[test]
fn version_mismatch_is_a_classified_fatal_error() {
    let (code, stdout) = run_helper(handshake(999).as_bytes());
    assert_eq!(code, 2, "{stdout}");
    let messages = lines(&stdout);
    assert_eq!(messages[0]["type"], "hello");
    assert_eq!(messages[1]["type"], "error");
    assert_eq!(messages[1]["class"], "version_mismatch");
    assert_eq!(messages[1]["fatal"], true);
}

#[test]
fn malformed_and_unknown_lines_are_classified() {
    let (code, stdout) = run_helper(b"not json\n");
    assert_eq!(code, 2, "{stdout}");
    assert_eq!(lines(&stdout)[1]["class"], "malformed_message");

    let (code, stdout) = run_helper(b"{\"type\":\"future_message\"}\n");
    assert_eq!(code, 2, "{stdout}");
    assert_eq!(lines(&stdout)[1]["class"], "unknown_message");
}

#[test]
fn oversize_line_is_rejected() {
    let mut input = vec![b'a'; MAX_LINE_BYTES + 1];
    input.push(b'\n');
    let (code, stdout) = run_helper(&input);
    assert_eq!(code, 2, "{stdout}");
    assert_eq!(lines(&stdout)[1]["class"], "oversize_message");
}

#[test]
fn eof_without_shutdown_exits_cleanly() {
    let (code, stdout) = run_helper(handshake(hfdesk_xet::protocol::PROTOCOL_VERSION).as_bytes());
    assert_eq!(code, 0, "{stdout}");
    assert_eq!(lines(&stdout)[1]["type"], "handshake_ok");
}
