// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//! HFDesk native Xet helper entry point.
//!
//! Exit codes: `0` clean end or shutdown, `2` protocol violation, `3` local
//! I/O failure. Protocol violations are reported as one classified error line
//! before exit; the input line itself is never echoed.

use std::io::{self, BufReader, BufWriter};

use hfdesk_xet::protocol::{
    ErrorClass, ErrorReport, HelperMessage, ReadOutcome, parse_client_message, read_line_bounded,
    write_message,
};
use hfdesk_xet::state::{Helper, Stop};

fn main() {
    std::process::exit(run());
}

fn run() -> i32 {
    let stdin = io::stdin();
    let stdout = io::stdout();
    let mut reader = BufReader::new(stdin.lock());
    let mut writer = BufWriter::new(stdout.lock());
    let mut helper = Helper::new();

    // The helper speaks first: the supervisor must never send a message before
    // it knows the protocol and the pinned hf-xet version.
    if write_message(&mut writer, &helper.hello()).is_err() {
        return 3;
    }

    loop {
        match read_line_bounded(&mut reader) {
            Ok(ReadOutcome::Eof) => return 0,
            Ok(ReadOutcome::Oversize) => return fail(&mut writer, ErrorClass::OversizeMessage),
            Ok(ReadOutcome::Line(line)) => match parse_client_message(&line) {
                Ok(message) => {
                    let outcome = helper.handle(message);
                    for reply in &outcome.replies {
                        if write_message(&mut writer, reply).is_err() {
                            return 3;
                        }
                    }
                    match outcome.stop {
                        Stop::Continue => {}
                        Stop::Clean => return 0,
                        Stop::Protocol => return 2,
                    }
                }
                // Malformed, oversized and unknown messages are fail-closed:
                // the helper cannot prove it understands the stream's intent.
                Err(class) => return fail(&mut writer, class),
            },
            Err(_) => return 3,
        }
    }
}

fn fail(writer: &mut impl io::Write, class: ErrorClass) -> i32 {
    let _ = write_message(
        writer,
        &HelperMessage::Error(ErrorReport {
            class,
            fatal: true,
            transfer_id: None,
        }),
    );
    2
}
