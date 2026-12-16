// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// The native Xet helper's control plane: one JSON object per line over the
// helper's private stdin/stdout, never payload bytes. This file is the Go side
// of the versioned protocol: it owns the process, the bounded framing, the
// transfer assignment and the lifecycle. The Rust helper is the other side;
// the CAS session and the reconstruction stay there.
//
// The helper speaks first (hello), the client answers with exactly one
// handshake, and only then may transfers start. A missing or incompatible
// protocol version is a typed CAPABILITY miss so the existing selection can
// fall back to HTTP; every other violation of the stream is a classified
// error, never a silent continue. Auth values travel only inside the framed
// start_transfer message: no error, log record or captured stderr text ever
// carries them.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// xetControlProtocolVersion is the only control-protocol version this
	// client speaks. The helper announces its own in hello before anything
	// else; the client handshake repeats it. Version 2 delivers one transfer
	// assignment in bounded batches: start_transfer carries the first batch
	// and the assignment's total unit count, continue_transfer the rest.
	// Version 3 adds the helper's progress heartbeat: cumulative written
	// bytes of an active transfer, which bounds a hung data plane with the
	// configured stall timeout. A peer of any other version is a capability
	// miss (HTTP fallback), never a partially understood stream.
	xetControlProtocolVersion = 3

	// Wire bounds, mirroring the helper's protocol module. The line bound is
	// the framing limit of one JSON message without its terminator; it bounds
	// every message, including each assignment batch, so a large unit layout
	// is split instead of raising it.
	xetControlMaxLineBytes   = 64 * 1024
	xetControlMaxTransferID  = 128
	xetControlMaxFileID      = 256
	xetControlMaxStagingPath = 4096
	xetControlMaxCASURL      = 2048
	xetControlMaxAuthToken   = 16 * 1024

	// xetDefaultMaxTransfers bounds concurrent transfers of one client well
	// below the helper's own 64-transfer limit: each active transfer holds a
	// checkpoint, a staging payload and a worker, so a smaller in-process
	// bound keeps resource use predictable without a public knob.
	xetDefaultMaxTransfers = 8

	// Lifecycle bounds. Every wait in this file is bounded by one of them (or
	// by the caller's context); none of them is a promise that the peer is
	// healthy, only that HFDesk keeps running.
	xetDefaultHandshakeTimeout = 10 * time.Second
	xetDefaultCancelTimeout    = 5 * time.Second
	xetDefaultShutdownTimeout  = 5 * time.Second
	xetDefaultKillTimeout      = 5 * time.Second
	xetDefaultWriteTimeout     = 10 * time.Second
	xetDefaultStderrLimit      = 4 * 1024

	// xetRedactedText replaces every auth value that would otherwise reach a
	// diagnostic surface.
	xetRedactedText = "[redacted]"
)

// xetAuthDescriptor is the CAS session descriptor for one helper transfer.
// Its fields are unexported and its formatting methods are redacted: only the
// JSON sent over the private control pipe carries the values.
type xetAuthDescriptor struct {
	casURL    string
	token     string
	expiresAt int64 // Unix seconds
}

// valid bounds the descriptor's shape without deciding Go's auth policy: the
// helper owns whether the CAS session is actually usable.
func (a xetAuthDescriptor) valid() bool {
	if a.casURL == "" || a.token == "" || a.expiresAt <= 0 {
		return false
	}
	if len(a.casURL) > xetControlMaxCASURL || len(a.token) > xetControlMaxAuthToken {
		return false
	}
	for _, r := range a.token {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return validXetCASURL(a.casURL)
}

// validXetCASURL mirrors the helper's CAS URL shape: bounded http(s) - or the
// filesystem local:// endpoint - without whitespace or control bytes.
func validXetCASURL(value string) bool {
	if value == "" || len(value) > xetControlMaxCASURL {
		return false
	}
	for _, r := range value {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
		return true
	}
	return strings.HasPrefix(value, "local://") && len(value) > len("local://")
}

// xetAuthSecrets lists the spellings of one auth descriptor that a diagnostic
// surface must never expose: the token, its Authorization header form, and the
// CAS URL (which may embed credentials).
func xetAuthSecrets(a xetAuthDescriptor) []string {
	var out []string
	if a.token != "" {
		out = append(out, a.token, "Bearer "+a.token)
	}
	if a.casURL != "" {
		out = append(out, a.casURL)
	}
	return out
}

func (a xetAuthDescriptor) String() string   { return "xet CAS auth " + xetRedactedText }
func (a xetAuthDescriptor) GoString() string { return a.String() }

// Format redacts every verb, so no formatting directive (%v, %+v, %#v, %q,
// %x, %d, ...) can expose a value.
func (a xetAuthDescriptor) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, xetRedactedText)
}

// xetWireAuth is the auth object of start_transfer. It must be serializable,
// so the values live in exported fields; every formatting method is redacted
// instead.
type xetWireAuth struct {
	CASURL      string `json:"cas_url"`
	AccessToken string `json:"access_token"`
	ExpiresAt   int64  `json:"expires_at"`
}

func (a xetWireAuth) String() string   { return "xet CAS auth " + xetRedactedText }
func (a xetWireAuth) GoString() string { return a.String() }

// Format redacts every verb for the wire form too.
func (a xetWireAuth) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, xetRedactedText)
}

// Client-to-helper wire messages. They carry control data only.
type xetWireHandshake struct {
	Type          string `json:"type"`
	Protocol      int    `json:"protocol"`
	ClientVersion string `json:"client_version,omitempty"`
}

type xetWireUnit struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// xetWireStartTransfer starts one assignment with its first unit batch.
// UnitTotal is the total number of units of the whole assignment; the helper
// accumulates further batches from xetWireContinueTransfer and starts the
// worker only when the last one arrived.
type xetWireStartTransfer struct {
	Type        string        `json:"type"`
	TransferID  string        `json:"transfer_id"`
	XetFileID   string        `json:"xet_file_id"`
	Size        int64         `json:"size"`
	Units       []xetWireUnit `json:"units"`
	UnitTotal   int           `json:"unit_total"`
	StagingPath string        `json:"staging_path"`
	Auth        xetWireAuth   `json:"auth"`
}

// xetWireContinueTransfer appends the next unit batch to a pending assignment.
type xetWireContinueTransfer struct {
	Type       string        `json:"type"`
	TransferID string        `json:"transfer_id"`
	Units      []xetWireUnit `json:"units"`
}

type xetWireCancel struct {
	Type       string `json:"type"`
	TransferID string `json:"transfer_id"`
}

type xetWireShutdown struct {
	Type string `json:"type"`
}

// xetWireUnits converts assigned units to their wire form. The result is never
// nil, so an empty batch encodes as [] rather than null.
func xetWireUnits(units []xetUnit) []xetWireUnit {
	out := make([]xetWireUnit, len(units))
	for i, u := range units {
		out[i] = xetWireUnit{Start: u.Start, End: u.End}
	}
	return out
}

// xetWireRangeUnits converts layout ranges to their wire form.
func xetWireRangeUnits(units []RangeProgress) []xetWireUnit {
	out := make([]xetWireUnit, len(units))
	for i, u := range units {
		out[i] = xetWireUnit{Start: u.Start, End: u.End}
	}
	return out
}

// xetStartFrameLenFor returns the encoded length of the start_transfer line
// carrying units for the given wire identities and real assignment fields.
// Staging path and auth values go through JSON encoding, so their escaping is
// accounted for exactly.
func xetStartFrameLenFor(transferID, fileID string, size int64, staging string, auth xetAuthDescriptor, units []xetWireUnit) int {
	wire := xetWireStartTransfer{
		Type:        "start_transfer",
		TransferID:  transferID,
		XetFileID:   fileID,
		Size:        size,
		Units:       units,
		StagingPath: staging,
		Auth:        xetWireAuth{CASURL: auth.casURL, AccessToken: auth.token, ExpiresAt: auth.expiresAt},
	}
	line, err := json.Marshal(wire)
	if err != nil {
		// Every field is a string or an integer, so encoding cannot fail;
		// treat an impossible failure as not fitting rather than trusting it.
		return xetControlMaxLineBytes + 1
	}
	return len(line)
}

// xetContinueFrameLen returns the encoded length of one continuation line.
func xetContinueFrameLen(transferID string, units []xetWireUnit) int {
	line, err := json.Marshal(xetWireContinueTransfer{Type: "continue_transfer", TransferID: transferID, Units: units})
	if err != nil {
		return xetControlMaxLineBytes + 1
	}
	return len(line)
}

// xetUnitMemberLen returns the encoded length of one unit object inside a
// units array.
func xetUnitMemberLen(u xetUnit) int {
	line, err := json.Marshal(xetWireUnit{Start: u.Start, End: u.End})
	if err != nil {
		return xetControlMaxLineBytes + 1
	}
	return len(line)
}

// xetBatchUnits splits one assignment into consecutive batches that each fit
// max bytes: the first as the start_transfer frame of this assignment, the rest
// as continuation frames under the same transfer id. Units keep their order,
// so the helper validates every batch against the previous one. ok=false means
// even a single unit cannot be framed, which a bounded assignment with a sane
// line limit cannot reach.
func xetBatchUnits(units []xetUnit, transferID string, size int64, staging string, auth xetAuthDescriptor, max int) ([][]xetUnit, bool) {
	if len(units) == 0 {
		return nil, false
	}
	startBase := xetStartFrameLenFor(strings.Repeat("t", xetControlMaxTransferID), strings.Repeat("f", xetControlMaxFileID), size, staging, auth, []xetWireUnit{})
	contBase := xetContinueFrameLen(transferID, []xetWireUnit{})
	var batches [][]xetUnit
	current := make([]xetUnit, 0, len(units))
	used := startBase
	for _, u := range units {
		memberLen := xetUnitMemberLen(u)
		cost := memberLen
		if len(current) > 0 {
			cost++ // the separating comma
		}
		if used+cost > max {
			if len(current) == 0 {
				return nil, false
			}
			batches = append(batches, current)
			current = make([]xetUnit, 0, len(units))
			used = contBase
			cost = memberLen
			if used+cost > max {
				return nil, false
			}
		}
		current = append(current, u)
		used += cost
	}
	return append(batches, current), true
}

// xetHelperMessage is the union of helper-to-client messages. Pointer fields
// distinguish an absent required value from a zero one; unknown fields are
// ignored so a same-version helper may add diagnostics. PreStart is the
// additive protocol-1 marker of a rejection issued before any worker started;
// a helper that predates it omits the field and it reads as false. Bytes is
// the additive protocol-3 progress heartbeat: cumulative written bytes of one
// transfer, never payload.
type xetHelperMessage struct {
	Type          string `json:"type"`
	Protocol      *int   `json:"protocol"`
	HelperVersion string `json:"helper_version"`
	HFXetVersion  string `json:"hf_xet_version"`
	TransferID    string `json:"transfer_id"`
	Start         *int64 `json:"start"`
	End           *int64 `json:"end"`
	Bytes         *int64 `json:"bytes"`
	Class         string `json:"class"`
	Fatal         bool   `json:"fatal"`
	PreStart      bool   `json:"pre_start"`
}

// parseXetHelperMessage decodes one framed line. The line itself is never
// echoed: a malformed message is reported by a fixed classification.
func parseXetHelperMessage(line []byte) (xetHelperMessage, error) {
	var msg xetHelperMessage
	if len(line) == 0 {
		return msg, newXetProtocolError("empty helper message")
	}
	if err := json.Unmarshal(line, &msg); err != nil {
		return msg, newXetProtocolError("helper message is not valid JSON")
	}
	return msg, nil
}

var (
	// errXetHelperUnavailable means the helper cannot be started (no
	// executable at the explicit path, or the platform refused it). It is a
	// capability miss, not a hard failure.
	errXetHelperUnavailable = errors.New("xet helper is unavailable")

	// errXetHelperIncompatible is the typed CAPABILITY miss of a missing or
	// incompatible control-protocol version. Selection falls back to HTTP;
	// the client never continues silently.
	errXetHelperIncompatible = errors.New("xet helper control protocol is incompatible")

	// errXetHelperProtocol is the base of every classified control-stream
	// violation: malformed or oversized messages, truncated input, unexpected
	// message order, invalid unit reports.
	errXetHelperProtocol = errors.New("xet helper protocol violation")

	// errXetHelperExited is the base of a helper process that ended while the
	// client still needed it.
	errXetHelperExited = errors.New("xet helper process ended")

	// errXetHelperReported is the base of an error the helper itself
	// classified for a transfer.
	errXetHelperReported = errors.New("xet helper reported an error")

	// errXetPreStart is the explicit outcome of a helper rejection issued
	// before any worker started (staging open, backend construction, worker
	// creation) or of a helper session that ended before start_transfer was
	// sent. No Xet byte of that assignment is trusted, so the same file may
	// retry over HTTP without inheriting the staging pair. A failure of a
	// transfer that may already have started is never this error.
	errXetPreStart = errors.New("xet helper rejected the transfer before it started")

	// errXetHelperClosed means the client was closed.
	errXetHelperClosed = errors.New("xet helper client is closed")

	// errXetWriteTimeout is one control line the owned writer could not
	// complete within its bound. It is a write failure like any other: the
	// session is failed and the lifecycle proceeds to kill. The line may
	// still be in flight in the OS.
	errXetWriteTimeout = errors.New("xet control write timed out")

	// errXetCallerCanceled marks a supervised control write that the caller's
	// own context ended. It is not a session failure: Transfer decides from
	// the write handoff whether nothing was sent or the assignment became
	// ambiguous, and returns the context error either way.
	errXetCallerCanceled = errors.New("xet control write ended by the caller")

	// errXetStall is the base of the stall watchdog's outcome: a helper that
	// stayed alive while its data plane delivered no write progress for the
	// whole stall timeout. It is network-eligible for the HTTP fallback and
	// never a cancellation.
	errXetStall = errors.New("xet helper transfer stalled")
)

// xetStallError is the bounded no-activity outcome of one transfer. It is
// classified network-eligible (isXetHTTPFallbackEligible): the durable
// checkpoint stays valid, the pair is preserved for a later Xet resume, and the
// independent HTTP transport may finish the same file.
type xetStallError struct{ timeout time.Duration }

func (e *xetStallError) Error() string {
	return fmt.Sprintf("%s: no write progress for %s", errXetStall.Error(), e.timeout)
}

func (e *xetStallError) Unwrap() error { return errXetStall }

// xetWriteDeadlineError is the outcome of a supervised write that the local
// deadline ended after its line was handed to the writer. It unwraps to
// errXetWriteTimeout and to the session failure recorded for that write, so
// classification is unchanged, while a handshake can tell it apart from a
// completed write followed by a separate stream failure (where a buffered
// reply must still be accepted).
type xetWriteDeadlineError struct{ session error }

func (e *xetWriteDeadlineError) Error() string {
	if e.session == nil {
		return errXetWriteTimeout.Error()
	}
	return e.session.Error()
}

func (e *xetWriteDeadlineError) Unwrap() []error {
	if e.session == nil {
		return []error{errXetWriteTimeout}
	}
	return []error{errXetWriteTimeout, e.session}
}

// xetProtocolError is one classified violation. Its detail is a fixed
// description written by this file, never the offending line.
type xetProtocolError struct{ detail string }

func newXetProtocolError(detail string) error { return &xetProtocolError{detail: detail} }

func (e *xetProtocolError) Error() string {
	return errXetHelperProtocol.Error() + ": " + e.detail
}

func (e *xetProtocolError) Unwrap() error { return errXetHelperProtocol }

// xetHelperExitError reports an ended helper. Status is a short fixed phrase or
// an exit code; the peer's raw output is never part of it.
type xetHelperExitError struct{ status string }

func (e *xetHelperExitError) Error() string {
	return errXetHelperExited.Error() + ": " + e.status
}

func (e *xetHelperExitError) Unwrap() error { return errXetHelperExited }

// xetExitStatus summarizes a wait error without quoting helper output.
func xetExitStatus(err error) string {
	if err == nil {
		return "clean exit"
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return fmt.Sprintf("exit code %d", code)
		}
		return "terminated by a signal"
	}
	return "wait failed"
}

// xetHelperError is a classified error reported by the helper for one
// transfer. The class is sanitized to the fixed vocabulary shape.
type xetHelperError struct {
	class string
	fatal bool
}

func (e *xetHelperError) Error() string {
	level := "transfer"
	if e.fatal {
		level = "fatal"
	}
	return fmt.Sprintf("%s: %s %s error", errXetHelperReported.Error(), level, e.class)
}

func (e *xetHelperError) Unwrap() error { return errXetHelperReported }

// xetPreStartError is the pre-start outcome: the helper or its session
// rejected the assignment before start_transfer could launch a worker. It
// unwraps only to errXetPreStart (never to the started-transfer classification
// or to the auth class), so a caller can tell it apart and no auth renewal is
// attempted for it. The cause stays in the message for diagnostics.
type xetPreStartError struct{ cause error }

func (e *xetPreStartError) Error() string {
	if e.cause == nil {
		return errXetPreStart.Error()
	}
	return errXetPreStart.Error() + ": " + e.cause.Error()
}

func (e *xetPreStartError) Unwrap() error { return errXetPreStart }

// xetPreStartOr wraps a pre-send session failure as the explicit pre-start
// outcome only when the helper ended or could not start. A protocol violation,
// a classified helper report or an orderly close stays deterministic: it must
// never be converted into an HTTP retry.
func xetPreStartOr(err error) error {
	if errors.Is(err, errXetHelperExited) || errors.Is(err, errXetHelperUnavailable) || errors.Is(err, errXetHelperIncompatible) {
		return &xetPreStartError{cause: err}
	}
	return err
}

// xetTransferFailure builds the terminal event error of one helper report. A
// pre-start report is the distinct outcome; every other report keeps its
// classified started-transfer error.
func xetTransferFailure(class string, preStart bool) error {
	herr := &xetHelperError{class: class}
	if preStart {
		return &xetPreStartError{cause: herr}
	}
	return herr
}

// xetAuthErrorClass is the helper's fixed class for a CAS authentication or
// credential failure: the only class a renewed CAS session may address.
const xetAuthErrorClass = "auth"

// isXetAuthError reports whether err is the helper's classified auth error.
// Network, integrity, protocol, cancellation and local I/O failures keep their
// own error and never trigger a renewal.
func isXetAuthError(err error) bool {
	var helperErr *xetHelperError
	return errors.As(err, &helperErr) && helperErr.class == xetAuthErrorClass
}

// isXetHTTPFallbackEligible reports whether err is the helper's classified
// terminal outcome of a transfer that may have started and whose class the
// independent HTTP transport may finish: NETWORK (transport, timeout or
// upstream availability) or INTEGRITY (reconstruction or verification of the
// assigned units), or this client's own bounded stall outcome (no write
// progress for the whole stall timeout, which is a network timeout in the same
// sense). All leave the durable checkpoint valid and say nothing permanent
// about the file itself. It reads the fixed wire vocabulary, never message
// text. Auth, cancelled, local_io, protocol and every other class stay
// deterministic: auth needs a credential decision, cancellation is the
// caller's outcome, local I/O is this host's disk, and a protocol violation
// must stay visible instead of being retried over another transport.
func isXetHTTPFallbackEligible(err error) bool {
	if errors.Is(err, errXetStall) {
		return true
	}
	var helperErr *xetHelperError
	if !errors.As(err, &helperErr) {
		return false
	}
	switch helperErr.class {
	case "network", "integrity":
		return true
	default:
		return false
	}
}

// xetSafeErrorClass keeps only a bounded lowercase identifier from the peer.
// Anything else becomes "unknown", so arbitrary helper text cannot smuggle a
// secret or terminal escape into an error.
func xetSafeErrorClass(class string) string {
	if class == "" || len(class) > 32 {
		return "unknown"
	}
	for _, b := range []byte(class) {
		if (b < 'a' || b > 'z') && b != '_' {
			return "unknown"
		}
	}
	return class
}

// xetHelperClientOptions configures one helper process.
type xetHelperClientOptions struct {
	// Executable is the explicit helper path. It must be absolute: this layer
	// never searches PATH.
	Executable string
	// ClientVersion is optional diagnostic text sent in the handshake.
	ClientVersion string
	// Auth is the CAS session descriptor sent with every transfer.
	Auth xetAuthDescriptor
	// Env is the complete environment of the helper process; nil inherits
	// the parent's environment unchanged. The installed transport passes the
	// forced-direct environment (xetHelperDirectEnv) of a run whose proxy
	// policy is provably direct; tests use it to select a fake helper.
	// Nothing in it is ever persisted.
	Env []string

	HandshakeTimeout time.Duration
	CancelTimeout    time.Duration
	ShutdownTimeout  time.Duration
	KillTimeout      time.Duration
	WriteTimeout     time.Duration
	// StallTimeout bounds how long a started transfer may go without a write
	// progress heartbeat from the helper before the bounded cancellation runs
	// and the transfer returns a network-eligible stall error (so the HTTP
	// fallback applies). It is the same resolved Settings.StallTimeout the
	// HTTP path uses; zero disables the watchdog and is never defaulted.
	StallTimeout time.Duration
	// MaxLineBytes bounds one control line in both directions.
	MaxLineBytes int
	// StderrLimit bounds the redacted stderr capture.
	StderrLimit int
	// MaxTransfers bounds concurrent transfers of this client. Zero uses
	// xetDefaultMaxTransfers; it is an internal seam, not a public knob.
	MaxTransfers int
}

// secrets lists the values the stderr capture must never expose.
func (o xetHelperClientOptions) secrets() []string {
	return xetAuthSecrets(o.Auth)
}

// xetTransferEventKind is one unit report or the transfer's terminal outcome.
type xetTransferEventKind int

const (
	xetEventUnit xetTransferEventKind = iota
	xetEventSuccess
	xetEventFailure
)

type xetTransferEvent struct {
	kind xetTransferEventKind
	unit xetUnit
	err  error
}

// xetTransferState is one active assignment. assigned/completed/lastProgress
// are guarded by the client mutex; events is a bounded queue read by the
// Transfer caller and progress is its coalesced activity signal.
type xetTransferState struct {
	id        string
	fileID    string
	staging   string
	size      int64
	units     []xetUnit
	auth      xetAuthDescriptor
	assigned  map[xetUnit]bool
	completed map[xetUnit]bool
	finished  bool
	events    chan xetTransferEvent

	// onProgress is the assignment's observability callback for accepted
	// heartbeats. It runs on the Transfer goroutine, never on the reader, and
	// never after Transfer returns.
	onProgress func(int64)

	// lastProgress is the last accepted cumulative byte count of the helper's
	// progress heartbeat. lastActivity is its UnixNano timestamp (also set at
	// transfer start), read by the stall watchdog without the client mutex.
	lastProgress int64
	lastActivity atomic.Int64
	// progress carries one coalesced wake-up per accepted heartbeat; it is
	// buffered so the reader never blocks on a busy transfer.
	progress chan struct{}
}

// xetWriteRequest is one framed control line handed to the owned writer
// goroutine. done is buffered so a caller that already timed out never blocks
// the writer.
type xetWriteRequest struct {
	line []byte
	done chan error
}

// xetHelperProcess owns one helper process and its three pipes. The wait
// goroutine is the only reaper; readerDone/stderrDone are closed by the two
// pipe goroutines started around it and writerDone by the single control
// writer.
type xetHelperProcess struct {
	cmd    *exec.Cmd
	stdin  *os.File
	stdout *os.File
	stderr *os.File

	// Control writes are serialized by one owned goroutine instead of a mutex
	// held across the OS write. writeCh is unbuffered; stopWrites is closed
	// exactly once (stopOnce) and makes the writer close stdin after the line
	// in flight. A caller waits for its own request with a timer, so a write
	// stuck in the OS can never hold up cancel, escalation or shutdown: none
	// of them needs the writer to make progress.
	writeCh    chan xetWriteRequest
	stopWrites chan struct{}
	stopOnce   sync.Once
	writerDone chan struct{}

	waitDone   chan struct{}
	waitErr    error // written before waitDone is closed
	readerDone chan struct{}
	stderrDone chan struct{}
	stderrSink *xetRedactedSink
}

// spawnXetHelper starts the explicit executable with private pipes. It never
// searches PATH and never lets a child inherit the terminal: stdin/stdout are
// the control stream and stderr is captured (bounded, redacted).
func spawnXetHelper(executable string, env []string, stderrLimit int, secrets []string, onExit func(error)) (*xetHelperProcess, error) {
	if err := validateXetHelperExecutable(executable); err != nil {
		return nil, err
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("xet helper: create the stdin pipe: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return nil, fmt.Errorf("xet helper: create the stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, fmt.Errorf("xet helper: create the stderr pipe: %w", err)
	}

	cmd := exec.Command(executable)
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	// nil inherits the parent environment; a non-nil Env is the complete
	// child environment, already a private copy rather than the process's
	// own.
	cmd.Env = env
	p := &xetHelperProcess{
		cmd:        cmd,
		stdin:      stdinW,
		stdout:     stdoutR,
		stderr:     stderrR,
		waitDone:   make(chan struct{}),
		readerDone: make(chan struct{}),
		stderrDone: make(chan struct{}),
		stderrSink: newXetRedactedSink(stderrLimit, secrets),
	}
	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return nil, fmt.Errorf("xet helper: start %s: %w", executable, err)
	}
	// The child owns these ends now; the parent keeps only the other side.
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()

	p.startWriter()
	go func() {
		waitErr := cmd.Wait()
		p.waitErr = waitErr
		if onExit != nil {
			onExit(waitErr)
		}
		close(p.waitDone)
	}()
	go func() {
		defer close(p.stderrDone)
		_, _ = io.CopyBuffer(p.stderrSink, p.stderr, make([]byte, 4096))
	}()
	return p, nil
}

// validateXetHelperExecutable enforces the explicit-path rule: an absolute,
// NUL-free path to an existing regular file. A missing file is classified as
// unavailable so the probe can fall back to HTTP.
func validateXetHelperExecutable(path string) error {
	if path == "" {
		return errors.New("xet helper executable path is empty")
	}
	if strings.ContainsRune(path, 0) {
		return errors.New("xet helper executable path contains a NUL byte")
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("xet helper executable %q is not an absolute path: this layer never searches PATH", path)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", errXetHelperUnavailable, path, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("xet helper executable %s is not a regular file", path)
	}
	return nil
}

// writeLine hands one framed line to the owned control writer and waits for
// that write no longer than timeout. A zero timeout waits without a bound.
// handedOff reports whether the writer accepted the line: after that point the
// helper may have received it, so a failure is ambiguous; before it, no byte
// of the line left this process.
//
// LIMIT (Windows): the anonymous pipe of os.Pipe is a synchronous handle that
// the Go runtime cannot register with its I/O completion port, so
// SetWriteDeadline is not supported there and Write blocks inside the OS once
// the pipe buffer is full. No write deadline is therefore relied on: the
// caller's timer is the portable bound. After a timeout the lifecycle
// proceeds to kill (or to close stdin); the kill closes the helper's read
// end, which releases the blocked Write. Closing the write end from another
// goroutine also releases it on Unix, but a synchronous Windows pipe write
// returns only once the peer end is gone: a grandchild that keeps the read
// end open can keep the writer goroutine alive until the process exits (the
// same documented limit as finish).
func (p *xetHelperProcess) writeLine(line []byte, timeout time.Duration) (handedOff bool, err error) {
	if timeout <= 0 {
		return p.writeLineContext(context.Background(), line)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	handedOff, err = p.writeLineContext(ctx, line)
	if errors.Is(err, context.DeadlineExceeded) {
		return handedOff, errXetWriteTimeout
	}
	return handedOff, err
}

// writeLineContext is writeLine bounded by ctx instead of a duration, so a
// caller's own stage budget covers the write exactly like its reads. An expiry
// after the handoff leaves the line in flight in the OS: the caller stops the
// helper, which releases the blocked write.
func (p *xetHelperProcess) writeLineContext(ctx context.Context, line []byte) (handedOff bool, err error) {
	req := xetWriteRequest{line: line, done: make(chan error, 1)}
	select {
	case p.writeCh <- req:
	case <-p.stopWrites:
		return false, errXetHelperClosed
	case <-ctx.Done():
		return false, ctx.Err()
	}
	select {
	case err := <-req.done:
		return true, err
	case <-ctx.Done():
		// Prefer a result that arrived together with the expiry.
		select {
		case err := <-req.done:
			return true, err
		default:
			return true, ctx.Err()
		}
	}
}

// startWriter starts the single goroutine that owns every write to the
// helper's stdin. It is called once, after the process started.
func (p *xetHelperProcess) startWriter() {
	p.writeCh = make(chan xetWriteRequest)
	p.stopWrites = make(chan struct{})
	p.writerDone = make(chan struct{})
	go p.writeLoop()
}

// writeLoop serializes the framed lines and closes stdin when it ends. A stop
// request is honored between lines, after the line in flight, so a message
// that was fully written (the orderly shutdown) is never lost before EOF.
func (p *xetHelperProcess) writeLoop() {
	defer close(p.writerDone)
	for {
		select {
		case <-p.stopWrites:
			_ = p.stdin.Close()
			return
		default:
		}
		select {
		case req := <-p.writeCh:
			_, err := p.stdin.Write(req.line)
			req.done <- err
		case <-p.stopWrites:
			_ = p.stdin.Close()
			return
		}
	}
}

// closeStdin asks the writer to stop and close the helper's input exactly
// once. It never waits for a blocked write: the writer observes the request
// after the line in flight, and the kill of the teardown releases that write.
func (p *xetHelperProcess) closeStdin() {
	p.stopOnce.Do(func() {
		if p.stopWrites == nil {
			if p.stdin != nil {
				_ = p.stdin.Close()
			}
			return
		}
		close(p.stopWrites)
	})
}

func (p *xetHelperProcess) kill() {
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

// finish joins the reaper, the two pipe goroutines and the control writer,
// killing the helper and closing the read ends if a peer or a grandchild keeps
// them open. Every wait is bounded and it reports whether the process was
// actually reaped.
//
// LIMIT: a process stuck in uninterruptible I/O cannot be reaped by any
// timeout. The single wait goroutine may then stay blocked inside the OS until
// the kernel releases it; no second goroutine is started for it, and the
// caller returns with this documented bound instead of blocking forever. The
// same limit applies to a control write blocked on a Windows anonymous pipe
// whose read end a grandchild keeps open: closing the write end cannot cancel
// a synchronous pipe write there, so the writer goroutine is left to the
// process exit after the bounded join.
func (p *xetHelperProcess) finish(timeout time.Duration) (reaped bool) {
	wait := func(ch chan struct{}) bool {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-ch:
			return true
		case <-timer.C:
			return false
		}
	}
	reaped = wait(p.waitDone)
	if !reaped {
		p.kill()
		reaped = wait(p.waitDone)
	}
	if !wait(p.readerDone) {
		_ = p.stdout.Close()
		wait(p.readerDone)
	}
	if !wait(p.stderrDone) {
		_ = p.stderr.Close()
		wait(p.stderrDone)
	}
	p.closeStdin()
	if p.writerDone != nil {
		if !wait(p.writerDone) {
			// Closing the write end interrupts the blocked write where the
			// platform supports it (Unix pollable pipes); on Windows the
			// kill above is what releases a synchronous pipe write.
			if p.stdin != nil {
				_ = p.stdin.Close()
			}
			wait(p.writerDone)
		}
	}
	_ = p.stdout.Close()
	_ = p.stderr.Close()
	p.stderrSink.finish()
	return reaped
}

// xetHelperClient is the Go sidecar client for one helper process. It
// implements xetTransferDriver, so the existing checkpoint engine and the
// existing Settings.xet injection can drive it.
type xetHelperClient struct {
	opts xetHelperClientOptions

	// startGate serializes the one spawn-and-handshake attempt and fences
	// Close: a holder is either starting or closing, never both.
	startGate chan struct{}
	started   bool
	startErr  error

	// mu guards the process handle, the transfer table, the handshake stage,
	// the retained helper versions and the session state.
	mu             sync.Mutex
	proc           *xetHelperProcess
	transfers      map[string]*xetTransferState
	handshakeStage int // 0: await hello, 1: await handshake_ok, 2: ready
	helperVersion  string
	hfXetVersion   string
	sessionErr     error
	closing        bool

	// transferSlots bounds concurrent transfers of this client.
	transferSlots chan struct{}

	sessionOnce sync.Once
	sessionDone chan struct{}
	handshakeCh chan xetHelperMessage

	nextTransferID atomic.Uint64

	closeOnce sync.Once
	closeErr  error
}

// newXetHelperClient validates the static configuration. The executable path
// is validated when the process is started, so an absent helper stays a
// capability miss. The CAS session may be supplied per transfer instead of
// statically (the installed helper learns it from the Hub's auth route), so a
// zero Auth is accepted; a partially filled one is rejected.
func newXetHelperClient(opts xetHelperClientOptions) (*xetHelperClient, error) {
	if opts.Auth != (xetAuthDescriptor{}) && !opts.Auth.valid() {
		return nil, errors.New("xet helper client: the CAS auth descriptor is incomplete or invalid")
	}
	if opts.MaxLineBytes == 0 {
		opts.MaxLineBytes = xetControlMaxLineBytes
	}
	if opts.MaxLineBytes < 64 {
		return nil, errors.New("xet helper client: the line bound is too small to frame a control message")
	}
	if opts.StderrLimit <= 0 {
		opts.StderrLimit = xetDefaultStderrLimit
	}
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = xetDefaultHandshakeTimeout
	}
	if opts.CancelTimeout <= 0 {
		opts.CancelTimeout = xetDefaultCancelTimeout
	}
	if opts.ShutdownTimeout <= 0 {
		opts.ShutdownTimeout = xetDefaultShutdownTimeout
	}
	if opts.KillTimeout <= 0 {
		opts.KillTimeout = xetDefaultKillTimeout
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = xetDefaultWriteTimeout
	}
	if opts.MaxTransfers <= 0 {
		opts.MaxTransfers = xetDefaultMaxTransfers
	}
	if opts.MaxTransfers > 64 {
		return nil, errors.New("xet helper client: the transfer bound exceeds the helper's own limit")
	}
	return &xetHelperClient{
		opts:          opts,
		transfers:     make(map[string]*xetTransferState),
		transferSlots: make(chan struct{}, opts.MaxTransfers),
		sessionDone:   make(chan struct{}),
		handshakeCh:   make(chan xetHelperMessage, 2),
		startGate:     make(chan struct{}, 1),
	}, nil
}

// capability reports the session state for a selection that needs no start.
// A terminal session failure - the shared per-run helper died - is a
// capability miss, so a file that has not started yet keeps the independent
// HTTP backend instead of inheriting the sticky session error. Transfers
// already using the helper keep their own deterministic error and checkpoint;
// this decides NEW selections only, and it never restarts the helper: a fresh
// Download or job retry resolves a new one.
func (c *xetHelperClient) capability() xetHelperCapability {
	select {
	case <-c.sessionDone:
		return xetHelperUnavailable
	default:
		return xetHelperCompatible
	}
}

// probe reports the helper capability for the existing selection rule. An
// incompatible or missing protocol is a capability miss with no error, and so
// is a terminal session failure of an already-started helper; every other
// failure stays an error and is never masked by an HTTP fallback.
func (c *xetHelperClient) probe(ctx context.Context) (xetHelperCapability, error) {
	err := c.start(ctx)
	switch {
	case err == nil:
		return c.capability(), nil
	case errors.Is(err, errXetHelperIncompatible):
		return xetHelperIncompatible, nil
	case errors.Is(err, errXetHelperUnavailable), errors.Is(err, os.ErrNotExist):
		return xetHelperUnavailable, nil
	default:
		return xetHelperUnavailable, err
	}
}

// start spawns the helper and completes the version handshake exactly once.
// A failed attempt is sticky: the process is gone and a later transfer must
// not silently continue. Acquiring the gate is context-aware so a cancelled
// caller does not wait behind another start.
func (c *xetHelperClient) start(ctx context.Context) error {
	select {
	case c.startGate <- struct{}{}:
		defer func() { <-c.startGate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if c.started {
		return c.startErr
	}
	c.started = true
	c.startErr = c.spawnAndHandshake(ctx)
	return c.startErr
}

func (c *xetHelperClient) spawnAndHandshake(ctx context.Context) error {
	select {
	case <-c.sessionDone:
		return c.sessionFailure()
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := spawnXetHelper(c.opts.Executable, c.opts.Env, c.opts.StderrLimit, c.opts.secrets(), c.processExited)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.proc = p
	c.mu.Unlock()
	go c.readLoop(p)

	if err := c.handshake(ctx); err != nil {
		c.stopProcess(p)
		return err
	}
	return nil
}

// handshake waits for hello, answers with the client handshake and requires
// handshake_ok, all under the explicit handshake timeout.
func (c *xetHelperClient) handshake(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, c.opts.HandshakeTimeout)
	defer cancel()

	hello, err := c.nextHandshakeMessage(ctx)
	if err != nil {
		return c.handshakeError(parent, err)
	}
	if hello.Protocol == nil || *hello.Protocol != xetControlProtocolVersion {
		c.failSession(errXetHelperIncompatible)
		return errXetHelperIncompatible
	}
	helperVersion := safeXetVersion(hello.HelperVersion)
	hfXetVersion := safeXetVersion(hello.HFXetVersion)
	c.mu.Lock()
	c.helperVersion = helperVersion
	c.hfXetVersion = hfXetVersion
	c.mu.Unlock()
	if err := c.sendMessageContext(ctx, xetWireHandshake{
		Type:          "handshake",
		Protocol:      xetControlProtocolVersion,
		ClientVersion: c.opts.ClientVersion,
	}); err != nil {
		// A session failure recorded concurrently with a completed write must
		// not hide a reply the helper already sent: nextHandshakeMessage drains
		// the buffered message first, and the failure surfaces on the next
		// read. A write the local deadline ended is different: the helper was
		// stopped for a line that never completed, so a queued reply does not
		// make the handshake succeed. A write error without either is the
		// outcome.
		// An expired handshake budget after the handoff stopped the helper
		// through failSession's bounded kill, so no blocked writer is left.
		if errors.Is(err, errXetWriteTimeout) {
			return c.handshakeError(parent, err)
		}
		if c.recordedSessionFailure() == nil {
			return err
		}
	}
	reply, err := c.nextHandshakeMessage(ctx)
	if err != nil {
		// The handshake budget classifies its own expiry: a write that
		// recorded the secondary write-timeout failure (a session exit) must
		// not turn the bounded handshake into a different outcome. A reply
		// that already arrived wins above, and a protocol violation keeps its
		// own classification.
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, errXetHelperExited) {
			return c.handshakeError(parent, ctxErr)
		}
		return c.handshakeError(parent, err)
	}
	if reply.Protocol == nil || *reply.Protocol != xetControlProtocolVersion {
		err := newXetProtocolError("handshake_ok carries a different protocol version")
		c.failSession(err)
		return err
	}
	// One redacted diagnostic at handshake: versions only, never the auth
	// descriptor or any CAS value.
	downloadLog.Info("xet helper ready",
		"protocol", xetControlProtocolVersion,
		"helper_version", helperVersion,
		"hf_xet_version", hfXetVersion,
	)
	return nil
}

// handshakeError preserves caller cancellation but turns the internal
// handshake deadline into a classified error.
func (c *xetHelperClient) handshakeError(parent context.Context, err error) error {
	if perr := parent.Err(); perr != nil {
		return perr
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errXetWriteTimeout) {
		return newXetProtocolError("handshake timed out")
	}
	return err
}

func (c *xetHelperClient) nextHandshakeMessage(ctx context.Context) (xetHelperMessage, error) {
	select {
	case msg := <-c.handshakeCh:
		return msg, nil
	case <-c.sessionDone:
		// Already-buffered handshake messages win over a concurrently
		// signalled session failure, mirroring the queued-events rule of the
		// transfer loop. The reader queues a fully received message before it
		// records a later stream failure, so a message that preceded the
		// failure is guaranteed visible once the failure is observed;
		// re-checking closes the window in which select could pick the
		// failure between the two events. The failure itself is never
		// dropped: it surfaces on the next read (or at the transfer's session
		// check), so a truncated stream is never a successful session.
		select {
		case msg := <-c.handshakeCh:
			return msg, nil
		default:
		}
		return xetHelperMessage{}, c.sessionFailure()
	case <-ctx.Done():
		return xetHelperMessage{}, ctx.Err()
	}
}

// readLoop owns the helper's stdout for the process lifetime: bounded framing,
// strict message routing and a classified failure instead of a silent stop.
func (c *xetHelperClient) readLoop(p *xetHelperProcess) {
	defer close(p.readerDone)
	r := bufio.NewReaderSize(p.stdout, c.opts.MaxLineBytes+2)
	for {
		line, err := readXetHelperLine(r, c.opts.MaxLineBytes)
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			c.controlStreamEnded()
			return
		case errors.Is(err, errXetLineTruncated):
			c.failProtocol(newXetProtocolError("truncated helper message at end of stream"))
			return
		case errors.Is(err, errXetLineOversize):
			c.failProtocol(newXetProtocolError("helper message exceeds the line limit"))
			return
		default:
			c.failProtocol(newXetProtocolError("reading the helper control stream failed"))
			return
		}
		msg, perr := parseXetHelperMessage(line)
		if perr != nil {
			c.failProtocol(perr)
			return
		}
		if !c.routeHelperMessage(msg) {
			return
		}
	}
}

var (
	// errXetLineOversize is one line beyond the framing bound. The stream
	// cannot be resynchronized safely, so reading stops.
	errXetLineOversize = errors.New("xet control line is oversized")

	// errXetLineTruncated is a final line without its terminator: the helper
	// died mid-write and the message cannot be trusted.
	errXetLineTruncated = errors.New("xet control line is truncated")
)

// readXetHelperLine reads one bounded line, accepting \n and stripping one
// trailing \r. A line longer than max is rejected without resynchronizing.
func readXetHelperLine(r *bufio.Reader, max int) ([]byte, error) {
	line, err := r.ReadSlice('\n')
	if err == nil {
		line = line[:len(line)-1]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) > max {
			return nil, errXetLineOversize
		}
		return line, nil
	}
	if errors.Is(err, bufio.ErrBufferFull) {
		return nil, errXetLineOversize
	}
	if errors.Is(err, io.EOF) {
		if len(line) != 0 {
			return nil, errXetLineTruncated
		}
		return nil, io.EOF
	}
	return nil, err
}

// controlStreamEnded classifies an unexpected EOF. During an orderly close the
// stream is expected to end and no session failure is manufactured.
func (c *xetHelperClient) controlStreamEnded() {
	c.mu.Lock()
	closing := c.closing
	c.mu.Unlock()
	if closing {
		return
	}
	c.failSession(&xetHelperExitError{status: "control stream ended"})
}

// routeHelperMessage validates message order and dispatches one message. It
// returns false when reading must stop.
func (c *xetHelperClient) routeHelperMessage(msg xetHelperMessage) bool {
	c.mu.Lock()
	stage := c.handshakeStage
	closing := c.closing
	c.mu.Unlock()
	if closing {
		// Shutdown is in progress: drain quietly; teardown closes the pipes.
		return true
	}
	if stage < 2 {
		switch stage {
		case 0:
			if msg.Type == "error" && xetSafeErrorClass(msg.Class) == "version_mismatch" {
				// The helper rejected our version before hello: a typed
				// capability miss, never a silent continue.
				c.failSession(errXetHelperIncompatible)
				return false
			}
			if msg.Type != "hello" {
				return c.failProtocol(newXetProtocolError("first helper message is not hello"))
			}
			if msg.Protocol == nil || *msg.Protocol != xetControlProtocolVersion {
				// A typed capability miss: selection may fall back to HTTP.
				c.failSession(errXetHelperIncompatible)
				return false
			}
			c.mu.Lock()
			c.handshakeStage = 1
			c.mu.Unlock()
			c.handshakeCh <- msg
			return true
		case 1:
			if msg.Type == "error" && xetSafeErrorClass(msg.Class) == "version_mismatch" {
				c.failSession(errXetHelperIncompatible)
				return false
			}
			if msg.Type != "handshake_ok" {
				return c.failProtocol(newXetProtocolError("helper did not accept the handshake"))
			}
			if msg.Protocol == nil || *msg.Protocol != xetControlProtocolVersion {
				return c.failProtocol(newXetProtocolError("handshake_ok carries a different protocol version"))
			}
			c.mu.Lock()
			c.handshakeStage = 2
			c.mu.Unlock()
			c.handshakeCh <- msg
			return true
		}
	}
	switch msg.Type {
	case "progress":
		return c.routeProgress(msg)
	case "completed_unit":
		return c.routeCompletedUnit(msg)
	case "success":
		return c.routeSuccess(msg)
	case "error":
		return c.routeError(msg)
	default:
		return c.failProtocol(newXetProtocolError("unexpected helper message type"))
	}
}

// routeProgress validates one helper progress heartbeat and turns it into
// activity for its transfer. It is advisory only: it never reports a unit and
// never advances durable coverage. The byte count feeds the stall watchdog and,
// through the assignment's OnProgress callback, the checkpoint's progress
// samples (reconstructed byte activity, never network traffic). A report for a
// transfer that already returned is late and ignored, like a stale error; a
// malformed one - missing fields, a negative or over-size count, or a value that
// does not strictly advance - is a protocol violation.
func (c *xetHelperClient) routeProgress(msg xetHelperMessage) bool {
	if msg.TransferID == "" || msg.Bytes == nil {
		return c.failProtocol(newXetProtocolError("progress is missing its transfer or byte count"))
	}
	bytes := *msg.Bytes
	c.mu.Lock()
	t := c.transfers[msg.TransferID]
	if t == nil || t.finished {
		c.mu.Unlock()
		return true
	}
	if bytes <= t.lastProgress || bytes > t.size {
		c.mu.Unlock()
		return c.failProtocol(newXetProtocolError("progress is out of range, repeated or not advancing"))
	}
	t.lastProgress = bytes
	c.mu.Unlock()
	t.lastActivity.Store(time.Now().UnixNano())
	select {
	case t.progress <- struct{}{}:
	default:
	}
	return true
}

// routeCompletedUnit validates a unit report against the assignment before it
// can reach the checkpoint callback: unknown transfer, unassigned range,
// out-of-bounds range and duplicates are protocol violations.
func (c *xetHelperClient) routeCompletedUnit(msg xetHelperMessage) bool {
	if msg.TransferID == "" || msg.Start == nil || msg.End == nil {
		return c.failProtocol(newXetProtocolError("completed_unit is missing its transfer or range"))
	}
	u := xetUnit{Start: *msg.Start, End: *msg.End}
	c.mu.Lock()
	t := c.transfers[msg.TransferID]
	valid := false
	if t != nil && !t.finished && t.assigned[u] && !t.completed[u] && u.validWithin(t.size) {
		t.completed[u] = true
		valid = true
	}
	c.mu.Unlock()
	if t == nil {
		return c.failProtocol(newXetProtocolError("completed_unit names an unknown transfer"))
	}
	if !valid {
		return c.failProtocol(newXetProtocolError("completed_unit is unassigned, out of bounds or duplicated"))
	}
	select {
	case t.events <- xetTransferEvent{kind: xetEventUnit, unit: u}:
		return true
	default:
		return c.failProtocol(newXetProtocolError("completed_unit overflowed the transfer queue"))
	}
}

// routeSuccess accepts a transfer success only for an active transfer whose
// every assigned unit was already reported; the checkpoint still applies its
// own exact-coverage gate to the durable record.
func (c *xetHelperClient) routeSuccess(msg xetHelperMessage) bool {
	if msg.TransferID == "" {
		return c.failProtocol(newXetProtocolError("success is missing its transfer"))
	}
	c.mu.Lock()
	t := c.transfers[msg.TransferID]
	complete := t != nil && !t.finished && len(t.completed) == len(t.assigned)
	if complete {
		t.finished = true
	}
	c.mu.Unlock()
	if t == nil {
		return c.failProtocol(newXetProtocolError("success names an unknown transfer"))
	}
	if !complete {
		return c.failProtocol(newXetProtocolError("success without exact unit coverage"))
	}
	select {
	case t.events <- xetTransferEvent{kind: xetEventSuccess}:
		return true
	default:
		return c.failProtocol(newXetProtocolError("success overflowed the transfer queue"))
	}
}

// routeError delivers a classified failure to its transfer, or ends the
// session for a fatal or untargeted report. A non-fatal report for a transfer
// that already returned is a stale reply and is ignored.
func (c *xetHelperClient) routeError(msg xetHelperMessage) bool {
	class := xetSafeErrorClass(msg.Class)
	if msg.TransferID == "" {
		c.failSession(&xetHelperError{class: class, fatal: true})
		return false
	}
	c.mu.Lock()
	t := c.transfers[msg.TransferID]
	if t != nil && !t.finished {
		t.finished = true
	} else {
		t = nil
	}
	c.mu.Unlock()
	if msg.Fatal {
		err := &xetHelperError{class: class, fatal: true}
		c.failSession(err)
		return false
	}
	if t == nil {
		return true
	}
	select {
	case t.events <- xetTransferEvent{kind: xetEventFailure, err: xetTransferFailure(class, msg.PreStart)}:
		return true
	default:
		return c.failProtocol(newXetProtocolError("error overflowed the transfer queue"))
	}
}

// failProtocol records a classified violation unless shutdown is already in
// progress.
func (c *xetHelperClient) failProtocol(err error) bool {
	c.mu.Lock()
	closing := c.closing
	c.mu.Unlock()
	if !closing {
		c.failSession(err)
	}
	return false
}

// failSession records the first session failure, wakes every active transfer
// and stops the helper. Later calls are no-ops.
func (c *xetHelperClient) failSession(err error) {
	if err == nil {
		err = errXetHelperExited
	}
	c.sessionOnce.Do(func() {
		c.mu.Lock()
		if c.sessionErr == nil {
			c.sessionErr = err
		}
		p := c.proc
		c.mu.Unlock()
		close(c.sessionDone)
		if p != nil {
			// The session is over: stop the control writer and kill the
			// helper. closeStdin never waits for a blocked write, and the
			// kill releases it.
			p.closeStdin()
			p.kill()
		}
	})
}

// signalSession wakes waiters without killing the helper; orderly shutdown
// uses it before asking the helper to stop.
func (c *xetHelperClient) signalSession(err error) {
	c.sessionOnce.Do(func() {
		c.mu.Lock()
		if c.sessionErr == nil {
			c.sessionErr = err
		}
		c.mu.Unlock()
		close(c.sessionDone)
	})
}

func (c *xetHelperClient) sessionFailure() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionErr != nil {
		return c.sessionErr
	}
	return errXetHelperExited
}

// processExited is the wait goroutine's callback: an exit that was not part of
// an orderly shutdown deterministically fails every active transfer.
func (c *xetHelperClient) processExited(waitErr error) {
	c.mu.Lock()
	closing := c.closing
	c.mu.Unlock()
	if closing {
		return
	}
	c.failSession(&xetHelperExitError{status: xetExitStatus(waitErr)})
}

// sendMessage frames and writes one client message with the generic write
// bound. Encoding failures and line-bound violations are classified; the
// caller's values are never quoted.
//
// A successful pipe write is not evidence that the session is healthy: while
// the helper exits, its stdin read end can outlive the control-stream failure
// the reader already recorded, so the write still lands in the pipe. The
// recorded failure therefore decides the result before and after the write; an
// orderly close keeps sending its best-effort shutdown message.
func (c *xetHelperClient) sendMessage(message any) error {
	_, err := c.sendMessageWithin(message, c.opts.WriteTimeout)
	return err
}

// sendMessageWithin is sendMessage with an explicit bound for the supervised
// control write. Lifecycle messages pass their own stage budget so a blocked
// write never extends it. handedOff reports whether the line was handed to the
// writer: only before that point is the helper guaranteed not to have
// received it.
func (c *xetHelperClient) sendMessageWithin(message any, timeout time.Duration) (handedOff bool, err error) {
	return c.sendMessageWith(message, func(p *xetHelperProcess, line []byte) (bool, error) {
		return p.writeLine(line, timeout)
	})
}

// sendMessageContext is sendMessage bounded by ctx instead of a duration: the
// handshake's own budget covers its write exactly like its reads.
func (c *xetHelperClient) sendMessageContext(ctx context.Context, message any) error {
	_, err := c.sendMessageWith(message, func(p *xetHelperProcess, line []byte) (bool, error) {
		return p.writeLineContext(ctx, line)
	})
	return err
}

// sendMessageWith frames one message and hands it to write, the supervised
// control write. handedOff reports whether the writer accepted the line; after
// that point a failure is ambiguous, before it the helper cannot have seen any
// byte of the message.
func (c *xetHelperClient) sendMessageWith(message any, write func(*xetHelperProcess, []byte) (bool, error)) (handedOff bool, err error) {
	line, err := json.Marshal(message)
	if err != nil {
		return false, errors.New("xet helper client: could not encode a control message")
	}
	if len(line) > c.opts.MaxLineBytes {
		return false, newXetProtocolError("client control message exceeds the line limit")
	}
	c.mu.Lock()
	p := c.proc
	closing := c.closing
	c.mu.Unlock()
	if p == nil {
		return false, errXetHelperUnavailable
	}
	if !closing {
		if err := c.recordedSessionFailure(); err != nil {
			return false, err
		}
	}
	handedOff, err = write(p, append(line, '\n'))
	if err != nil {
		if errors.Is(err, errXetCallerCanceled) {
			// The caller's own context ended this line: nothing is classified
			// as a session failure, the handoff tells Transfer what to do.
			return handedOff, err
		}
		if errors.Is(err, errXetHelperClosed) {
			// The orderly close records errXetHelperClosed itself, so
			// preferring the recorded failure keeps that outcome while a
			// concurrent session failure is never replaced by the generic
			// closed-writer error.
			if serr := c.recordedSessionFailure(); serr != nil {
				return handedOff, serr
			}
			return handedOff, errXetHelperClosed
		}
		timedOut := errors.Is(err, errXetWriteTimeout) || errors.Is(err, context.DeadlineExceeded)
		status := "control write failed"
		if timedOut {
			status = "control write timed out"
		}
		xerr := &xetHelperExitError{status: status}
		c.failSession(xerr)
		// A concurrent failure (a protocol violation, the helper's death) is
		// the real cause; never mask it with the secondary write error.
		failure := c.sessionFailure()
		if timedOut && failure == xerr {
			// The local deadline, not a concurrent stream failure, ended the
			// write: keep that distinguishable for the handshake.
			return handedOff, &xetWriteDeadlineError{session: failure}
		}
		return handedOff, failure
	}
	if !closing {
		return true, c.recordedSessionFailure()
	}
	return handedOff, nil
}

// recordedSessionFailure returns the session error already recorded by the
// reader, the reaper or an orderly close, or nil while the session is healthy.
func (c *xetHelperClient) recordedSessionFailure() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionErr
}

// Transfer implements xetTransferDriver over the control protocol. Completed
// units are handed to the caller's callback in order; the callback runs the
// checkpoint's report path (payload sync, durable record, claim recheck). The
// transfer succeeds only on the helper's success message, which the checkpoint
// then revalidates against its durable layout.
//
// While the assignment runs, the helper's progress heartbeat feeds a stall
// watchdog when a stall timeout is configured: a helper that stays alive but
// stops writing is bounded-cancelled and reported as a network-eligible stall,
// never as a cancellation. Accepted heartbeats are also handed to the
// assignment's OnProgress callback on this goroutine, so observability can
// never outlive the transfer.
func (c *xetHelperClient) Transfer(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
	if completed == nil {
		return errors.New("xet helper client: no completed callback")
	}
	// The caller's cancellation is its own outcome, exactly like after a start
	// attempt.
	if err := ctx.Err(); err != nil {
		return err
	}
	// A session that ended (or could not start) before start_transfer is
	// written is the PRE-START outcome: no worker can have started, so the
	// caller may retry the same file over HTTP. The caller's own cancellation
	// stays a cancellation, and a protocol violation or classified helper
	// report keeps its deterministic error - neither is a fallback.
	if err := c.start(ctx); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return xetPreStartOr(err)
	}
	select {
	case <-c.sessionDone:
		return xetPreStartOr(c.sessionFailure())
	default:
	}
	// Bound concurrent transfers. Waiting honors the item context, and the
	// session is rechecked because the helper may have died while waiting.
	select {
	case c.transferSlots <- struct{}{}:
		defer func() { <-c.transferSlots }()
	case <-ctx.Done():
		return ctx.Err()
	case <-c.sessionDone:
		return xetPreStartOr(c.sessionFailure())
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.sessionDone:
		return xetPreStartOr(c.sessionFailure())
	default:
	}
	t, err := c.newTransfer(req)
	if err != nil {
		return err
	}
	// The write handoff decides the outcome: before it the assignment
	// provably was not sent, so a session failure is the PRE-START outcome
	// and the same file may retry over HTTP. After it the helper may have
	// queued unit reports, a terminal message or a success, so the transfer
	// stays registered while failAfterSession drains them; only the helper's
	// own pre-start rejection can still become a pre-start outcome.
	handedOff, err := c.sendStart(ctx, t)
	if err != nil {
		if !handedOff {
			c.removeTransfer(t.id)
			// The caller's cancellation is its own outcome, never the
			// pre-start HTTP retry: nothing was sent and no worker can exist.
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			return xetPreStartOr(err)
		}
		if cerr := ctx.Err(); cerr != nil {
			// The assignment may already be running: stop it with the bounded
			// cancellation, keep every unit report it already delivered, and
			// return the caller's outcome instead of the write error.
			c.stopAfterCancel(t, ctx, completed)
			c.removeTransfer(t.id)
			return cerr
		}
		drained := c.failAfterSession(t, completed)
		c.removeTransfer(t.id)
		return drained
	}
	defer c.removeTransfer(t.id)

	// Activity watchdog: the helper heartbeats cumulative write progress from
	// its reconstruction loop, so silence - not legitimate long unit work -
	// bounds a hung data plane. Zero disables it.
	stall := c.opts.StallTimeout
	var stallTimer *time.Timer
	var stallC <-chan time.Time
	resetStall := func() {}
	if stall > 0 {
		stallTimer = time.NewTimer(stall)
		defer stallTimer.Stop()
		stallC = stallTimer.C
		resetStall = func() {
			if !stallTimer.Stop() {
				select {
				case <-stallTimer.C:
				default:
				}
			}
			stallTimer.Reset(stall)
		}
	}
	// deliverProgress feeds the watchdog and hands the latest accepted
	// heartbeat to the assignment's observability callback. It runs on this
	// goroutine, so the callback can never outlive Transfer; coalesced
	// heartbeats deliver only their newest value.
	deliverProgress := func() {
		resetStall()
		c.mu.Lock()
		bytes := t.lastProgress
		onProgress := t.onProgress
		c.mu.Unlock()
		if onProgress != nil && bytes > 0 {
			onProgress(bytes)
		}
	}

	for {
		// Already-buffered protocol events win over a concurrently signalled
		// session failure: a unit the helper reported before it died is still
		// checkpointed, so a retry can reuse it. If the failure select wins
		// instead, failAfterSession drains the same queue before failing.
		select {
		case <-t.progress:
			deliverProgress()
		default:
		}
		select {
		case ev := <-t.events:
			if err := c.applyTransferEvent(t, ev, completed); err != nil || ev.kind != xetEventUnit {
				return err
			}
			continue
		default:
		}
		select {
		case <-t.progress:
			deliverProgress()
		case <-stallC:
			// The helper may have advanced while this loop was in the
			// checkpoint callback, or its wake-up may still be queued: only
			// genuine silence is a stall.
			if idle := time.Since(time.Unix(0, t.lastActivity.Load())); idle < stall {
				stallTimer.Reset(stall - idle)
				continue
			}
			if err := ctx.Err(); err != nil {
				// A caller cancellation that raced the watchdog stays a
				// cancellation.
				return c.cancelTransfer(t, ctx, nil)
			}
			select {
			case <-c.sessionDone:
				// The session failed at the watchdog's edge (the helper
				// died): its own classified outcome is more precise than a
				// stall and must keep its deterministic classification.
				return c.failAfterSession(t, completed)
			default:
			}
			return c.stallTransfer(t, ctx)
		case <-ctx.Done():
			return c.cancelTransfer(t, ctx, nil)
		case <-c.sessionDone:
			return c.failAfterSession(t, completed)
		case ev := <-t.events:
			if err := c.applyTransferEvent(t, ev, completed); err != nil || ev.kind != xetEventUnit {
				return err
			}
		}
	}
}

// failAfterSession applies every queued protocol event before the session
// failure is returned. Once the reader finished, no further event can be
// enqueued, and the queue is bounded by the assignment (one report per unit
// plus a terminal message), so the drain terminates. Terminal events are
// honored: a queued failure keeps its more specific error, a queued success is
// a success (the checkpoint still revalidates coverage).
func (c *xetHelperClient) failAfterSession(t *xetTransferState, completed func(xetUnit) error) error {
	c.mu.Lock()
	p := c.proc
	c.mu.Unlock()
	if p != nil {
		// The helper is dead (or the reader failed), so its stdout reaches EOF
		// after the bytes it already wrote. Bounded in case a grandchild keeps
		// the write end open.
		select {
		case <-p.readerDone:
		case <-time.After(c.opts.KillTimeout):
		}
	}
	var terminal error
	succeeded := false
	for {
		select {
		case ev := <-t.events:
			switch ev.kind {
			case xetEventUnit:
				if err := completed(ev.unit); err != nil {
					c.cancelTransferQuiet(t)
					return err
				}
			case xetEventSuccess:
				succeeded = true
			case xetEventFailure:
				if terminal == nil {
					terminal = ev.err
				}
			}
		default:
			switch {
			case succeeded:
				return nil
			case terminal != nil:
				return terminal
			default:
				return c.sessionFailure()
			}
		}
	}
}

// applyTransferEvent runs one queued event. A unit is handed to the caller's
// checkpoint callback; a callback error means the transfer cannot succeed and
// the helper transfer is stopped. A nil result for a terminal event ends the
// transfer.
func (c *xetHelperClient) applyTransferEvent(t *xetTransferState, ev xetTransferEvent, completed func(xetUnit) error) error {
	switch ev.kind {
	case xetEventUnit:
		if err := completed(ev.unit); err != nil {
			c.cancelTransferQuiet(t)
			return err
		}
		return nil
	case xetEventSuccess:
		return nil
	case xetEventFailure:
		return ev.err
	default:
		return newXetProtocolError("unknown transfer event")
	}
}

// newTransfer validates one assignment against the same shape the helper
// enforces and registers it. It never includes the assignment in an error.
func (c *xetHelperClient) newTransfer(req xetTransferRequest) (*xetTransferState, error) {
	if req.Size <= 0 || req.Descriptor.size != req.Size {
		return nil, errors.New("xet helper client: the transfer size is invalid")
	}
	if !validXetFileID(req.Descriptor.fileID) {
		return nil, errors.New("xet helper client: the Xet file identity is invalid")
	}
	if !validXetStagingPath(req.Staging) {
		return nil, errors.New("xet helper client: the staging path is not an absolute bounded path")
	}
	if len(req.Units) == 0 {
		return nil, errors.New("xet helper client: the transfer has no assigned units")
	}
	var next int64
	for _, u := range req.Units {
		if !u.validWithin(req.Size) || u.Start < next {
			return nil, errors.New("xet helper client: the assigned units are not ascending non-overlapping subranges")
		}
		next = u.End + 1
	}
	id := fmt.Sprintf("t-%d-%d", os.Getpid(), c.nextTransferID.Add(1))
	t := &xetTransferState{
		id:         id,
		fileID:     req.Descriptor.fileID,
		staging:    req.Staging,
		size:       req.Size,
		units:      append([]xetUnit(nil), req.Units...),
		auth:       req.Auth,
		onProgress: req.OnProgress,
		assigned:   make(map[xetUnit]bool, len(req.Units)),
		completed:  make(map[xetUnit]bool, len(req.Units)),
		// One unit report per assigned unit plus one terminal message always
		// fits; the reader rejects anything beyond the assignment first.
		events: make(chan xetTransferEvent, len(req.Units)+2),
		// One coalesced activity wake-up; the watchdog timestamp is the
		// authoritative activity record, the channel only avoids polling.
		progress: make(chan struct{}, 1),
	}
	t.lastActivity.Store(time.Now().UnixNano())
	for _, u := range req.Units {
		t.assigned[u] = true
	}
	c.mu.Lock()
	c.transfers[id] = t
	c.mu.Unlock()
	return t, nil
}

func (c *xetHelperClient) removeTransfer(id string) {
	c.mu.Lock()
	delete(c.transfers, id)
	c.mu.Unlock()
}

// sendStart assigns the transfer in bounded batches: the first message carries
// the first unit batch and the assignment's total unit count, every later one a
// continuation batch of the same transfer. The line bound applies to each
// message, never to the assignment as a whole, so a persisted layout of any
// unit count is delivered without being rewritten.
//
// Auth values are serialized only here, and only after the stderr capture
// learned them. The item context covers every write exactly like the rest of
// the transfer - a cancelled item stops it between batches - and the generic
// write bound still caps a caller without a deadline. handedOff reports whether
// any batch was handed to the control writer: once one was, the helper may hold
// part of the assignment, so a later failure is never "nothing was sent".
func (c *xetHelperClient) sendStart(ctx context.Context, t *xetTransferState) (handedOff bool, err error) {
	auth := t.auth
	if !auth.valid() {
		auth = c.opts.Auth
	}
	if !auth.valid() {
		return false, errors.New("xet helper client: no usable CAS session for the transfer")
	}
	c.learnAuthSecrets(auth)
	batches, ok := xetBatchUnits(t.units, t.id, t.size, t.staging, auth, c.opts.MaxLineBytes)
	if !ok {
		return false, newXetProtocolError("the assignment cannot be framed within the line limit")
	}
	authWire := xetWireAuth{
		CASURL:      auth.casURL,
		AccessToken: auth.token,
		ExpiresAt:   auth.expiresAt,
	}
	for i, batch := range batches {
		var message any
		if i == 0 {
			message = xetWireStartTransfer{
				Type:        "start_transfer",
				TransferID:  t.id,
				XetFileID:   t.fileID,
				Size:        t.size,
				Units:       xetWireUnits(batch),
				UnitTotal:   len(t.units),
				StagingPath: t.staging,
				Auth:        authWire,
			}
		} else {
			message = xetWireContinueTransfer{
				Type:       "continue_transfer",
				TransferID: t.id,
				Units:      xetWireUnits(batch),
			}
		}
		writeCtx, cancel := context.WithTimeout(ctx, c.opts.WriteTimeout)
		sent, werr := c.sendMessageWith(message, func(p *xetHelperProcess, line []byte) (bool, error) {
			handed, werr := p.writeLineContext(writeCtx, line)
			if werr != nil && ctx.Err() != nil {
				// The caller ended the write, not the local bound: report that
				// separately so an unsent line never fails the shared session.
				return handed, fmt.Errorf("%w: %w", errXetCallerCanceled, ctx.Err())
			}
			return handed, werr
		})
		cancel()
		handedOff = handedOff || sent
		if werr != nil {
			return handedOff, werr
		}
		if cerr := ctx.Err(); cerr != nil {
			// The caller cancelled between batches: the assignment is
			// partially sent, which the handoff already reports.
			return handedOff, fmt.Errorf("%w: %w", errXetCallerCanceled, cerr)
		}
	}
	return handedOff, nil
}

// learnAuthSecrets extends the stderr redaction capture with a transfer's auth
// values before they are written to the helper.
func (c *xetHelperClient) learnAuthSecrets(auth xetAuthDescriptor) {
	c.mu.Lock()
	p := c.proc
	c.mu.Unlock()
	if p != nil {
		p.stderrSink.addSecrets(xetAuthSecrets(auth))
	}
}

// cancelTransfer asks the helper to cancel, waits a bounded time for its
// terminal acknowledgement and escalates to kill+reap on timeout. It returns
// the caller's cancellation error when that context is done; a live caller
// context (the stall watchdog) gets nil and decides the outcome itself. A
// non-nil keep receives every unit report that arrives before the
// acknowledgement, so a transfer stopped in the ambiguous start-write window
// keeps its durable progress; the ordinary in-loop cancel passes nil and leaves
// those units to the next run.
//
// One budget covers the cancel line and the acknowledgement wait: the timer
// starts before the supervised write, so a helper that stopped reading stdin
// cannot extend the cancellation past CancelTimeout.
//
// Blast radius: the transfers of one client share one helper process. If the
// cancelled transfer does not acknowledge within CancelTimeout, escalation
// ends that process, so sibling transfers fail deterministically with the
// session error; every checkpoint preserves its staging pair for a later
// resume instead of publishing anything unproven.
func (c *xetHelperClient) cancelTransfer(t *xetTransferState, ctx context.Context, keep func(xetUnit) error) error {
	timer := time.NewTimer(c.opts.CancelTimeout)
	defer timer.Stop()
	if _, err := c.sendMessageWithin(xetWireCancel{Type: "cancel", TransferID: t.id}, c.opts.CancelTimeout); err != nil {
		c.escalate()
		return ctx.Err()
	}
	for {
		select {
		case ev := <-t.events:
			if ev.kind == xetEventUnit {
				if keep != nil {
					_ = keep(ev.unit)
				}
				continue
			}
			// Only a terminal message acknowledges the cancellation; an
			// ordinary in-loop cancel leaves a unit uncheckpointed on
			// purpose (the next run re-requests it).
			return ctx.Err()
		case <-timer.C:
			c.escalate()
			return ctx.Err()
		case <-c.sessionDone:
			return ctx.Err()
		}
	}
}

// stopAfterCancel stops a transfer whose assignment may have reached the
// helper after the caller cancelled: the bounded cancellation runs first and
// every unit report it delivers is handed to the checkpoint. When the session
// ended, the remaining queued reports are drained through the same bounded
// path, so a cancelled transfer keeps what the helper already made durable.
func (c *xetHelperClient) stopAfterCancel(t *xetTransferState, ctx context.Context, completed func(xetUnit) error) {
	_ = c.cancelTransfer(t, ctx, completed)
	if c.recordedSessionFailure() != nil {
		_ = c.failAfterSession(t, completed)
	}
}

// cancelTransferQuiet performs the same bounded cancellation without
// overriding the caller's real error.
func (c *xetHelperClient) cancelTransferQuiet(t *xetTransferState) {
	ctx, cancel := context.WithTimeout(context.Background(), c.opts.CancelTimeout)
	defer cancel()
	_ = c.cancelTransfer(t, ctx, nil)
}

// stallTransfer ends a transfer whose helper delivered no write progress for
// the whole stall timeout. The bounded cancellation runs first (with the
// documented blast radius of its escalation), then the watchdog's own
// network-eligible outcome is returned so the caller may finish the file over
// HTTP with the Xet pair preserved. A caller cancellation that raced the
// watchdog stays a cancellation.
func (c *xetHelperClient) stallTransfer(t *xetTransferState, ctx context.Context) error {
	_ = c.cancelTransfer(t, ctx, nil)
	if err := ctx.Err(); err != nil {
		return err
	}
	return &xetStallError{timeout: c.opts.StallTimeout}
}

// escalate asks the control writer to close the helper's input, kills it and
// waits a bounded time for the reaper. Neither step waits for a blocked
// control write: the stop request is a signal and the kill releases the write.
// The wait goroutine remains the only reaper. It ends the whole shared helper,
// so siblings fail deterministically (see cancelTransfer).
func (c *xetHelperClient) escalate() {
	c.mu.Lock()
	p := c.proc
	c.mu.Unlock()
	if p == nil {
		return
	}
	p.closeStdin()
	p.kill()
	select {
	case <-p.waitDone:
	case <-time.After(c.opts.KillTimeout):
	}
}

// stopProcess tears down a process whose start failed.
func (c *xetHelperClient) stopProcess(p *xetHelperProcess) {
	p.closeStdin()
	p.kill()
	select {
	case <-p.waitDone:
	case <-time.After(c.opts.KillTimeout):
	}
	p.finish(c.opts.KillTimeout)
}

// Close performs an orderly shutdown: wake every transfer, fence with an
// in-flight start, send shutdown within the shutdown budget, close stdin (EOF
// is an equivalent stop request), wait the rest of that budget, kill if needed
// and always reap. A blocked control write consumes the same budget instead of
// extending it. It is idempotent.
func (c *xetHelperClient) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closing = true
		c.mu.Unlock()
		c.signalSession(errXetHelperClosed)

		// Fence with an in-flight start. A start that acquires the gate after
		// this point sees the closed session and returns without spawning; one
		// already inside finishes (and is stopped by the closed session) before
		// Close decides whether there is a process to reap.
		c.startGate <- struct{}{}
		<-c.startGate

		c.mu.Lock()
		p := c.proc
		c.mu.Unlock()
		if p == nil {
			return
		}
		// One shutdown budget covers both the orderly line and the wait for
		// the helper to exit. The write is supervised with that budget
		// itself: a helper that stopped reading stdin must not postpone the
		// kill past it.
		deadline := time.Now().Add(c.opts.ShutdownTimeout)
		_, _ = c.sendMessageWithin(xetWireShutdown{Type: "shutdown"}, c.opts.ShutdownTimeout)
		p.closeStdin()

		remaining := time.Until(deadline)
		if remaining <= 0 {
			p.kill()
		} else {
			timer := time.NewTimer(remaining)
			select {
			case <-p.waitDone:
				timer.Stop()
			case <-ctx.Done():
				timer.Stop()
				p.kill()
			case <-timer.C:
				p.kill()
			}
		}
		if !p.finish(c.opts.KillTimeout) {
			c.closeErr = fmt.Errorf("%w: the helper process was not reaped within %s after kill", errXetHelperExited, c.opts.KillTimeout)
		}
		// finish joined the stderr reader, so the bounded redacted capture is
		// complete here. A terminal session failure - not this orderly close -
		// is surfaced once with the versions the handshake already retained,
		// instead of being discarded.
		c.mu.Lock()
		sessionErr := c.sessionErr
		c.mu.Unlock()
		if sessionErr != nil && !errors.Is(sessionErr, errXetHelperClosed) {
			c.reportSessionFailure(sessionErr)
		}
	})
	return c.closeErr
}

// reportSessionFailure emits the one diagnostic of a terminal session
// failure: the bounded, redacted helper stderr and the sanitized versions the
// handshake already retained. The stderr capture never stores an auth value,
// and the session error is a classified error of this file, so neither the
// CAS URL nor a token can reach the record.
func (c *xetHelperClient) reportSessionFailure(sessionErr error) {
	helperVersion, hfXetVersion := c.helperVersions()
	downloadLog.Warn("xet helper session failed; new files keep the HTTP transport",
		"error", sessionErr,
		"helper_version", helperVersion,
		"hf_xet_version", hfXetVersion,
		"stderr", c.stderrText(),
	)
}

// stderrText returns the bounded, redacted helper stderr for diagnostics. It
// never carries an auth value.
func (c *xetHelperClient) stderrText() string {
	c.mu.Lock()
	p := c.proc
	c.mu.Unlock()
	if p == nil {
		return ""
	}
	return p.stderrSink.String()
}

// helperVersions returns the sanitized helper and hf-xet versions retained from
// the handshake (empty when the helper did not report a safe value).
func (c *xetHelperClient) helperVersions() (helperVersion, hfXetVersion string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.helperVersion, c.hfXetVersion
}

// safeXetVersion keeps only a bounded printable version string. A value that
// could inject log content is dropped rather than partially sanitized.
func safeXetVersion(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 128 {
		return ""
	}
	for _, b := range []byte(value) {
		if b < 0x21 || b > 0x7e {
			return ""
		}
	}
	return value
}

// validXetFileID mirrors the helper's identity bound: non-empty, bounded
// printable ASCII.
func validXetFileID(value string) bool {
	if value == "" || len(value) > xetControlMaxFileID {
		return false
	}
	for _, b := range []byte(value) {
		if b < 0x21 || b > 0x7e {
			return false
		}
	}
	return true
}

// validXetStagingPath mirrors the helper's path bound: absolute, bounded and
// NUL-free. Admission and containment remain the caller's responsibility.
func validXetStagingPath(value string) bool {
	return value != "" &&
		len(value) <= xetControlMaxStagingPath &&
		!strings.ContainsRune(value, 0) &&
		filepath.IsAbs(value)
}

// xetRedactedSink is a bounded stderr capture that never stores a complete
// auth value. It keeps only the longest pending suffix that could still be a
// prefix of a secret, so a secret split across writes is redacted too.
type xetRedactedSink struct {
	mu      sync.Mutex
	secrets [][]byte
	pending []byte
	out     bytes.Buffer
	limit   int
	closed  bool
}

func newXetRedactedSink(limit int, secrets []string) *xetRedactedSink {
	s := &xetRedactedSink{limit: limit}
	for _, secret := range secrets {
		if secret != "" {
			s.secrets = append(s.secrets, []byte(secret))
		}
	}
	return s
}

// addSecrets extends the redaction set. It is called with the auth values of a
// transfer before that transfer is written to the helper; the sink's own mutex
// makes it safe against the stderr reader.
func (s *xetRedactedSink) addSecrets(secrets []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		known := false
		for _, existing := range s.secrets {
			if string(existing) == secret {
				known = true
				break
			}
		}
		if !known {
			s.secrets = append(s.secrets, []byte(secret))
		}
	}
}

// Write always accepts the whole chunk: the capture is bounded by keeping at
// most limit bytes, and the helper must never block on its stderr pipe.
func (s *xetRedactedSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return len(p), nil
	}
	s.pending = append(s.pending, p...)
	s.drain(false)
	return len(p), nil
}

// String returns the captured text, redacting a still-pending partial secret.
func (s *xetRedactedSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drain(false)
	return s.out.String()
}

// finish flushes the capture at end of stream: an unmatched pending suffix can
// only be a partial secret and is redacted rather than exposed.
func (s *xetRedactedSink) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.drain(true)
	s.closed = true
	s.pending = nil
}

// drain emits only bytes that cannot be part of a secret. In final mode the
// pending suffix is redacted as a whole.
func (s *xetRedactedSink) drain(final bool) {
	for {
		matchAt, matchLen := -1, 0
		for _, secret := range s.secrets {
			if i := bytes.Index(s.pending, secret); i >= 0 && (matchAt < 0 || i < matchAt || (i == matchAt && len(secret) > matchLen)) {
				matchAt, matchLen = i, len(secret)
			}
		}
		if matchAt >= 0 {
			s.emit(s.pending[:matchAt])
			s.emit([]byte(xetRedactedText))
			s.pending = s.pending[matchAt+matchLen:]
			continue
		}
		if final {
			if len(s.pending) > 0 {
				s.emit([]byte(xetRedactedText))
			}
			s.pending = nil
			return
		}
		// Keep the longest suffix that is a prefix of some secret.
		keep := 0
		for _, secret := range s.secrets {
			max := len(secret) - 1
			if max > len(s.pending) {
				max = len(s.pending)
			}
			for l := max; l > keep; l-- {
				if bytes.Equal(s.pending[len(s.pending)-l:], secret[:l]) {
					keep = l
					break
				}
			}
		}
		s.emit(s.pending[:len(s.pending)-keep])
		if keep == 0 {
			s.pending = s.pending[:0]
		} else {
			copy(s.pending, s.pending[len(s.pending)-keep:])
			s.pending = s.pending[:keep]
		}
		return
	}
}

func (s *xetRedactedSink) emit(p []byte) {
	if len(p) == 0 {
		return
	}
	room := s.limit - s.out.Len()
	if room <= 0 {
		return
	}
	if len(p) > room {
		p = p[:room]
	}
	_, _ = s.out.Write(p)
}
