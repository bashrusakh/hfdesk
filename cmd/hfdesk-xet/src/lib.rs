// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//! Native Xet helper for HFDesk.
//!
//! This crate is the Rust side of the Xet transport boundary. It currently
//! implements the P2a skeleton only: a versioned JSON-lines control protocol
//! over stdin/stdout and a minimal in-memory transfer state machine. It does
//! not contact CAS, reconstruct data, or open the staging payload yet.
//!
//! The Go server remains the owner of planning, job state, paths, write
//! admission, resume metadata, verification and publication. The helper
//! receives only control data: identities, sizes, absolute unit ranges, the
//! staging path and a minimal session descriptor. Payload bytes never cross
//! this boundary.

pub mod protocol;
pub mod state;
