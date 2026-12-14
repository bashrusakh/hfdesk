// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//! Native Xet helper for HFDesk.
//!
//! This crate is the Rust side of the Xet transport boundary:
//!
//! - [`protocol`] - the versioned, bounded JSON-lines control protocol over
//!   stdin/stdout and its in-memory transfer state machine ([`state`]);
//! - [`transfer`] - the data plane of one assignment: safe staging open,
//!   bounded positional writes, self-aggregated unit coverage and the Xet
//!   range streams;
//! - [`driver`] - event-driven coordination of control messages and transfer
//!   workers, including deferred cancellation acknowledgements and bounded
//!   shutdown.
//!
//! The Go server remains the owner of planning, job state, paths, write
//! admission, resume metadata, verification and publication. The helper
//! receives only control data: identities, sizes, absolute unit ranges, the
//! staging path and a minimal session descriptor. Payload bytes never cross
//! this boundary.

pub mod driver;
pub mod protocol;
pub mod state;
pub mod transfer;
