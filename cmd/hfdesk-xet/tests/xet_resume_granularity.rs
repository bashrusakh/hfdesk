// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//! Opt-in measurement of Xet resume unit granularity against the offline
//! `local://` CAS.
//!
//! The helper reconstructs assigned units sequentially and Go checkpoints a
//! unit only when it is fully reconstructed, so the unit layout bounds the
//! worst-case work lost on cancel: with `Concurrency` units the largest unit is
//! about `size / Concurrency`. One large deterministic fixture is seeded into a
//! `local://` CAS once, then the same file is reconstructed under several
//! layouts: total wall time, unit (= range request) count, helper process I/O
//! counters and the worst-case uncommitted loss are reported per layout.
//!
//! The upstream API exposes no CAS request counters; only per-stream byte
//! progress exists, which the helper protocol does not forward. Wall time and
//! the `/proc/<pid>/io` process counters (Linux) are therefore proxies, not
//! CAS-side request counts.
//!
//! Each run gets a fresh helper process and a fresh helper cache directory, so
//! no run inherits cached chunks from an earlier one. Layouts are warmed up and
//! then measured in alternating order; the CAS itself is warmed by the first
//! run and stays in the OS page cache, which `read_bytes` exposes.
//!
//! It is `#[ignore]`d so normal CI does not pay for it. Run it under a heavy
//! slot in release mode (debug reconstruction is not representative):
//!
//! ```text
//! cargo test --release --test xet_resume_granularity -- --ignored --nocapture
//! ```

use std::collections::BTreeSet;
use std::fs::File;
use std::io::{BufRead, BufReader, Read, Write};
use std::path::{Path, PathBuf};
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use xet::xet_session::{Sha256Policy, XetFileInfo, XetSessionBuilder};

const SYNTHETIC_TOKEN: &str = "hf_synthetic_TOKEN_do_not_leak_0123456789";

/// Fixture size: the largest of the suggested 64-256 MiB range. It keeps the
/// seed payload and the CAS on one machine comfortably while being large
/// enough that a default layout's largest unit is tens of MiB.
const FIXTURE_SIZE: usize = 256 * 1024 * 1024;

/// Measured unit counts.
///
/// * 8 is the current default (`Concurrency` defaults to 8): 32 MiB units here,
///   and 12.5 GiB units for a 100 GiB file.
/// * 64, 512 and 1024 probe how per-unit setup cost scales. 1024 already
///   approaches the 64 KiB start_transfer control line that bounds any finer
///   layout, so it is the practical upper end.
const LAYOUTS: &[usize] = &[8, 64, 512, 1024];

const WARMUP_RUNS: usize = 1;
const MEASURED_RUNS: usize = 3;

/// One scratch directory removed on drop.
struct Scratch(PathBuf);

impl Scratch {
    fn new(tag: &str) -> Self {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let path = std::env::temp_dir().join(format!(
            "hfdesk-xet-granularity-{tag}-{}-{}",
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
    /// Spawns a helper whose HOME/cache directories are private to this run, so
    /// no chunk cache is carried over from an earlier layout.
    fn spawn(scratch: &Scratch, tag: &str) -> Self {
        let env_root = scratch.path(tag);
        for dir in ["home", "xdg", "hf", "xet-cache"] {
            std::fs::create_dir_all(env_root.join(dir)).expect("child env dir");
        }
        let mut command = Command::new(env!("CARGO_BIN_EXE_hfdesk-xet"));
        command
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .env("HOME", env_root.join("home"))
            .env("XDG_CACHE_HOME", env_root.join("xdg"))
            .env("HF_HOME", env_root.join("hf"))
            .env("HF_XET_CACHE", env_root.join("xet-cache"));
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
        let line = self
            .lines
            .recv_timeout(Duration::from_secs(120))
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
    staging: &Path,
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

/// The exact partition `pkg/hfdownloader.buildRangeLayout(size, n)` produces.
/// Kept in sync deliberately: the measurement must describe the layout the Go
/// checkpoint actually persists, not a convenient approximation.
fn go_range_layout(size: i64, n: usize) -> Vec<(i64, i64)> {
    let mut n = n as i64;
    if n < 1 || size / n <= 0 {
        n = 1;
    }
    let chunk = size / n;
    (0..n)
        .map(|i| {
            let start = i * chunk;
            let end = if i == n - 1 {
                size - 1
            } else {
                start + chunk - 1
            };
            (start, end)
        })
        .collect()
}

/// Process I/O counters of the helper from `/proc/<pid>/io`.
#[derive(Clone, Copy, Default)]
struct IoCounters {
    rchar: u64,
    wchar: u64,
    syscr: u64,
    syscw: u64,
    read_bytes: u64,
    write_bytes: u64,
}

impl IoCounters {
    #[cfg(target_os = "linux")]
    fn sample(pid: u32) -> Option<Self> {
        let text = std::fs::read_to_string(format!("/proc/{pid}/io")).ok()?;
        let mut counters = Self::default();
        for line in text.lines() {
            // `/proc/<pid>/io` lines are `name: value`.
            let (name, value) = line.split_once(':')?;
            let value: u64 = value.trim().parse().ok()?;
            match name {
                "rchar" => counters.rchar = value,
                "wchar" => counters.wchar = value,
                "syscr" => counters.syscr = value,
                "syscw" => counters.syscw = value,
                "read_bytes" => counters.read_bytes = value,
                "write_bytes" => counters.write_bytes = value,
                _ => {}
            }
        }
        Some(counters)
    }

    #[cfg(not(target_os = "linux"))]
    fn sample(_pid: u32) -> Option<Self> {
        // No equivalent process-wide I/O counters are assumed off Linux.
        None
    }

    fn delta(self, before: Self) -> Self {
        Self {
            rchar: self.rchar.saturating_sub(before.rchar),
            wchar: self.wchar.saturating_sub(before.wchar),
            syscr: self.syscr.saturating_sub(before.syscr),
            syscw: self.syscw.saturating_sub(before.syscw),
            read_bytes: self.read_bytes.saturating_sub(before.read_bytes),
            write_bytes: self.write_bytes.saturating_sub(before.write_bytes),
        }
    }
}

/// One reconstruction of the fixture under one layout.
struct RunStats {
    elapsed: Duration,
    units: usize,
    io: Option<IoCounters>,
}

fn run_once(
    scratch: &Scratch,
    cas_url: &str,
    info: &XetFileInfo,
    size: i64,
    units: &[(i64, i64)],
    tag: &str,
) -> RunStats {
    let staging = scratch.path(&format!("{tag}.incomplete"));
    let file = File::create(&staging).expect("create staging");
    file.set_len(size as u64).expect("preallocate staging");
    drop(file);

    let mut helper = Helper::spawn(scratch, &format!("{tag}-env"));
    helper.handshake();
    let pid = helper.child.id();
    let before = IoCounters::sample(pid);

    let transfer_id = format!("t-{tag}");
    let started = Instant::now();
    helper.send(&start_transfer(
        &transfer_id,
        &info.hash,
        size,
        units,
        &staging,
        cas_url,
    ));
    let messages = helper.read_until("success");
    let elapsed = started.elapsed();

    let after = IoCounters::sample(pid);
    helper.shutdown();

    // Success is last and every unit report precedes it.
    let success = messages.last().expect("success message");
    assert_eq!(success["type"], "success");
    assert_eq!(success["transfer_id"], transfer_id);
    let reported: BTreeSet<(i64, i64)> = messages
        .iter()
        .filter(|message| message["type"] == "completed_unit")
        .map(|message| {
            (
                message["start"].as_i64().expect("start"),
                message["end"].as_i64().expect("end"),
            )
        })
        .collect();
    let assigned: BTreeSet<(i64, i64)> = units.iter().copied().collect();
    assert_eq!(reported, assigned, "{messages:?}");

    verify_payload(&staging, scratch, size);
    let _ = std::fs::remove_file(&staging);

    RunStats {
        elapsed,
        units: reported.len(),
        io: before.zip(after).map(|(before, after)| after.delta(before)),
    }
}

/// Compares the staging payload against the seeded fixture in bounded chunks.
/// The fixture is regenerated instead of kept: the caller seeds and then each
/// run verifies, so the measurement holds at most one payload copy.
fn verify_payload(staging: &Path, scratch: &Scratch, size: i64) {
    let expected_path = scratch.path("expected.bin");
    assert!(
        expected_path.exists(),
        "the expected payload must be written before verification"
    );
    let mut expected = BufReader::new(File::open(&expected_path).expect("open expected"));
    let mut actual = BufReader::new(File::open(staging).expect("open staging"));
    let mut expected_buf = vec![0u8; 4 * 1024 * 1024];
    let mut actual_buf = vec![0u8; 4 * 1024 * 1024];
    let mut offset = 0i64;
    loop {
        let n = expected.read(&mut expected_buf).expect("read expected");
        if n == 0 {
            break;
        }
        actual
            .read_exact(&mut actual_buf[..n])
            .expect("read staging");
        assert_eq!(
            actual_buf[..n],
            expected_buf[..n],
            "payload mismatch at offset {offset}"
        );
        offset += n as i64;
    }
    let mut trailing = [0u8; 1];
    assert_eq!(
        actual.read(&mut trailing).expect("read trailing"),
        0,
        "staging payload is longer than the fixture"
    );
    assert_eq!(offset, size, "staging payload length");
}

fn human_mib(bytes: u64) -> f64 {
    bytes as f64 / (1024.0 * 1024.0)
}

#[test]
#[ignore = "opt-in measurement: run with --ignored --nocapture under a heavy slot"]
fn resume_unit_granularity_measurement() {
    let scratch = Scratch::new("measure");
    let data = deterministic_bytes(FIXTURE_SIZE, 0x0123_4567_89ab_cdef);
    // Verification compares against this file, so only one payload copy is
    // held in memory at a time.
    std::fs::write(scratch.path("expected.bin"), &data).expect("write expected payload");
    let (cas_url, info) = seed_cas(&scratch, &data);
    let size = info.file_size.expect("uploaded size") as i64;
    assert_eq!(size as usize, data.len());
    drop(data);

    let layouts: Vec<Vec<(i64, i64)>> = LAYOUTS.iter().map(|&n| go_range_layout(size, n)).collect();

    println!(
        "\nfixture: {} MiB, CAS: local://, helper: release={}",
        FIXTURE_SIZE / (1024 * 1024),
        !cfg!(debug_assertions)
    );
    println!(
        "layout  units  worst_case_loss_mib  median_ms  min_ms  MiB/s  rchar_MiB  syscr  read_MiB  wchar_MiB"
    );

    // Warm every layout once (CAS into the page cache), then measure in
    // alternating order so no layout always runs on a colder cache.
    for (index, units) in layouts.iter().enumerate() {
        for warmup in 0..WARMUP_RUNS {
            let _ = run_once(
                &scratch,
                &cas_url,
                &info,
                size,
                units,
                &format!("l{index}-w{warmup}"),
            );
        }
    }

    let mut measured: Vec<Vec<RunStats>> = (0..layouts.len()).map(|_| Vec::new()).collect();
    for round in 0..MEASURED_RUNS {
        let order: Vec<usize> = if round % 2 == 0 {
            (0..layouts.len()).collect()
        } else {
            (0..layouts.len()).rev().collect()
        };
        for index in order {
            let stats = run_once(
                &scratch,
                &cas_url,
                &info,
                size,
                &layouts[index],
                &format!("l{index}-r{round}"),
            );
            measured[index].push(stats);
        }
    }

    for (index, runs) in measured.iter().enumerate() {
        // The median run describes the layout; its I/O counters are printed
        // because each run is a fresh helper process.
        let mut order: Vec<usize> = (0..runs.len()).collect();
        order.sort_by_key(|&run| runs[run].elapsed);
        let median_run = &runs[order[order.len() / 2]];
        let med = median_run.elapsed;
        let min = runs
            .iter()
            .map(|run| run.elapsed)
            .min()
            .expect("measured run");
        // Units are processed sequentially and checkpointed whole, so the
        // largest unit is exactly the worst-case uncommitted loss on cancel.
        let max_unit = layouts[index]
            .iter()
            .map(|(start, end)| end - start + 1)
            .max()
            .expect("non-empty layout");
        // The process counters are a Linux-only probe: when they are
        // unavailable the timing, throughput and unit results stay, and the
        // counter columns say N/A instead of a made-up zero.
        let io = median_run.io;
        let mib = |value: Option<u64>| match value {
            Some(bytes) => format!("{:.1}", human_mib(bytes)),
            None => "N/A".to_string(),
        };
        let count = |value: Option<u64>| match value {
            Some(value) => value.to_string(),
            None => "N/A".to_string(),
        };
        println!(
            "{:>6}  {:>5}  {:>19.1}  {:>9.1}  {:>6.1}  {:>5.1}  {:>9}  {:>5}  {:>8}  {:>8}",
            LAYOUTS[index],
            median_run.units,
            max_unit as f64 / (1024.0 * 1024.0),
            med.as_secs_f64() * 1000.0,
            min.as_secs_f64() * 1000.0,
            FIXTURE_SIZE as f64 / (1024.0 * 1024.0) / med.as_secs_f64(),
            mib(io.map(|io| io.rchar)),
            count(io.map(|io| io.syscr)),
            mib(io.map(|io| io.read_bytes)),
            mib(io.map(|io| io.wchar)),
        );
        for run in runs {
            println!(
                "        run: {:>8.1} ms  units={}",
                run.elapsed.as_secs_f64() * 1000.0,
                run.units
            );
        }
    }
}
