// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//! HFDesk native Xet helper entry point.
//!
//! Exit codes: `0` clean end or shutdown, `2` protocol violation, `3` local
//! I/O failure. Protocol violations are reported as one classified error line
//! before exit; the input line itself is never echoed.
//!
//! The control stream is read on its own thread and the transfer workers push
//! their events into the same queue, so one event loop can abort a cancelled
//! transfer while a sibling keeps running and can wait for every writer to
//! stop before exiting.

use std::io::{self, BufReader, BufWriter};
use std::sync::mpsc::RecvTimeoutError;
use std::time::Instant;

use hfdesk_xet::driver::{Event, SHUTDOWN_TIMEOUT, Step, TransferSession};
use hfdesk_xet::protocol::{HelperMessage, ReadOutcome, read_line_bounded, write_message};
use hfdesk_xet::transfer::XetBackendFactory;

fn main() {
    std::process::exit(run());
}

fn run() -> i32 {
    let mut session = TransferSession::new(std::sync::Arc::new(XetBackendFactory::new()));
    let stdout = io::stdout();
    let mut writer = BufWriter::new(stdout.lock());

    // The helper speaks first: the supervisor must never send a message before
    // it knows the protocol and the pinned hf-xet version.
    if write_message(&mut writer, &session.hello()).is_err() {
        return 3;
    }

    let events = session.event_sender();
    let reader = std::thread::Builder::new()
        .name("hfdesk-xet-stdin".to_string())
        .spawn(move || {
            let stdin = io::stdin();
            let mut reader = BufReader::new(stdin.lock());
            loop {
                let event = match read_line_bounded(&mut reader) {
                    Ok(ReadOutcome::Line(line)) => Event::Line(line),
                    Ok(ReadOutcome::Eof) => Event::Eof,
                    Ok(ReadOutcome::Oversize) => Event::Oversize,
                    Err(_) => Event::ReadError,
                };
                let terminal = matches!(event, Event::Eof | Event::Oversize | Event::ReadError);
                if events.send(event).is_err() || terminal {
                    return;
                }
            }
        });
    if reader.is_err() {
        return 3;
    }

    let mut deadline: Option<Instant> = None;
    loop {
        let event = match deadline {
            Some(deadline_at) => {
                let remaining = deadline_at.saturating_duration_since(Instant::now());
                match session.recv_timeout(remaining) {
                    Ok(event) => event,
                    Err(RecvTimeoutError::Timeout | RecvTimeoutError::Disconnected) => return 0,
                }
            }
            None => match session.recv() {
                Some(event) => event,
                None => return 0,
            },
        };
        let step = session.step(event);
        if session.is_shutting_down() && deadline.is_none() {
            // Bound the wait for cancelled workers; upstream abort is expected
            // to finish long before this.
            deadline = Some(Instant::now() + SHUTDOWN_TIMEOUT);
        }
        match step {
            Step::Continue(replies) => {
                if write_replies(&mut writer, &replies).is_err() {
                    return 3;
                }
            }
            Step::Stop { code, replies } => {
                let _ = write_replies(&mut writer, &replies);
                return code;
            }
        }
    }
}

fn write_replies(writer: &mut impl io::Write, replies: &[HelperMessage]) -> io::Result<()> {
    for reply in replies {
        write_message(writer, reply)?;
    }
    Ok(())
}
