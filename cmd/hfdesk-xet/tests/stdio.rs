// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//! Process-level checks of the stdio boundary: framing, exit codes and the
//! guarantee that an auth value never appears in helper output.

use std::io::Write;
use std::process::{Command, Stdio};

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

#[test]
fn handshake_start_cancel_shutdown_never_echoes_the_token() {
    let input = format!(
        "{handshake}\
         {{\"type\":\"start_transfer\",\"transfer_id\":\"t-1\",\"xet_file_id\":\"{id}\",\"size\":8,\"units\":[{{\"start\":0,\"end\":7}}],\"staging_path\":\"/tmp/t-1.incomplete\",\"auth\":{{\"cas_url\":\"https://cas.example.test/xet\",\"access_token\":\"{SYNTHETIC_TOKEN}\",\"expires_at\":1700000000}}}}\n\
         {{\"type\":\"cancel\",\"transfer_id\":\"t-1\"}}\n\
         {{\"type\":\"shutdown\"}}\n",
        handshake = handshake(1),
        id = "c".repeat(64),
    );
    let (code, stdout) = run_helper(input.as_bytes());
    assert_eq!(code, 0, "{stdout}");
    assert!(!stdout.contains(SYNTHETIC_TOKEN), "{stdout}");

    let messages = lines(&stdout);
    assert_eq!(messages[0]["type"], "hello");
    assert_eq!(messages[0]["protocol"], 1);
    assert!(messages[0]["hf_xet_version"].is_string());
    assert_eq!(messages[1]["type"], "handshake_ok");
    assert_eq!(messages[2]["type"], "error");
    assert_eq!(messages[2]["class"], "cancelled");
    assert_eq!(messages[2]["transfer_id"], "t-1");
    assert_eq!(messages.len(), 3);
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
    let (code, stdout) = run_helper(handshake(1).as_bytes());
    assert_eq!(code, 0, "{stdout}");
    assert_eq!(lines(&stdout)[1]["type"], "handshake_ok");
}
