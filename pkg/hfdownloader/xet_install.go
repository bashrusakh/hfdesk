// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// The installed Xet helper boundary: discovery next to the HFDesk executable,
// release-identity verification against the embedded payload, the one
// capability probe per run and the per-run ownership of the helper process.
// The helper is the data-plane sidecar of the same release (issue #143); an
// installation without it keeps the HTTP transport unchanged.
//
// Nothing here is a public setting. The helper is looked up only in the
// explicit directory of the running executable, never through PATH, and no
// token, CAS URL or full installation path reaches a log record.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

const (
	// xetHelperBaseName is the helper's file name; Windows appends .exe.
	xetHelperBaseName = "hfdesk-xet"
)

// xetHelperExecutableName is the platform file name of the installed helper.
func xetHelperExecutableName() string {
	if runtime.GOOS == "windows" {
		return xetHelperBaseName + ".exe"
	}
	return xetHelperBaseName
}

// xetHelperSearchDir resolves where the installed helper is expected: the
// directory of the running executable. It is a package variable (not a public
// setting) so tests can point it at a prepared helper directory.
var xetHelperSearchDir = func() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Dir(exe), nil
}

// findXetHelperExecutable returns the helper's absolute path inside dir after
// proving it is an existing regular executable file. PATH is never consulted.
// Errors name the file, never the directory: an installation path may embed a
// user name.
func findXetHelperExecutable(dir string) (string, error) {
	name := xetHelperExecutableName()
	if dir == "" || !filepath.IsAbs(dir) {
		return "", fmt.Errorf("the directory of %s is unknown", name)
	}
	path := filepath.Join(dir, name)
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%s is not installed: %w", name, os.ErrNotExist)
		}
		if errors.Is(err, os.ErrPermission) {
			return "", fmt.Errorf("cannot inspect %s: %w", name, os.ErrPermission)
		}
		return "", fmt.Errorf("cannot inspect %s: %w", name, os.ErrInvalid)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file: %w", name, os.ErrInvalid)
	}
	// Windows has no executable mode bit: a regular .exe is the executable.
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not executable: %w", name, os.ErrPermission)
	}
	return path, nil
}

// xetHelperFileHasDigest reports whether the file at path hashes to want. It
// follows a symlink on purpose: findXetHelperExecutable accepted the path by
// what launching it would reach, so verification must read those same bytes.
// A path that stops being a regular file between the two inspections is a
// mismatch, never an error.
func xetHelperFileHasDigest(path string, want [sha256.Size]byte) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	var got [sha256.Size]byte
	copy(got[:], h.Sum(nil))
	return got == want, nil
}

// xetHelperCapabilityName is the bounded diagnostic spelling of a capability.
func xetHelperCapabilityName(capability xetHelperCapability) string {
	switch capability {
	case xetHelperCompatible:
		return "compatible"
	case xetHelperIncompatible:
		return "incompatible"
	default:
		return "unavailable"
	}
}

// xetHelperErrorSummary reduces a helper error to a bounded, redacted phrase.
// The underlying error may embed the full installation path, raw helper output
// or a session value, so it is classified, never quoted.
func xetHelperErrorSummary(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, os.ErrNotExist):
		return "not installed"
	case errors.Is(err, os.ErrPermission):
		return "not executable by this user"
	case errors.Is(err, os.ErrInvalid):
		return "not a regular executable file"
	case errors.Is(err, errXetHelperIncompatible):
		return "control protocol is incompatible"
	case errors.Is(err, errXetHelperProtocol):
		return "control protocol violation"
	case errors.Is(err, errXetHelperExited):
		return "process ended during startup"
	case errors.Is(err, errXetHelperClosed):
		return "client was closed during startup"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "startup was cancelled"
	default:
		return "could not be started"
	}
}

// selectXetHelperExecutable chooses the helper to start and returns "" when
// none can be used, having logged one bounded reason. The adjacent installed
// helper is trusted only when it is the same release as the embedded payload:
// its SHA-256 must equal the payload's digest. A stale or unreadable adjacent
// helper is ignored with one bounded warning (never its path) and the verified
// embedded copy is extracted instead, so a stale helper never degrades a
// release build to HTTP while a usable payload exists. A build without a
// payload keeps the previous behavior - the adjacent helper is used - with one
// bounded diagnostic that its integrity cannot be checked against a release.
// A payload that exists but cannot be read is an extraction failure: it never
// makes an unverified adjacent helper trusted.
func selectXetHelperExecutable(helperDir string) string {
	external, externalErr := findXetHelperExecutable(helperDir)
	payload, payloadErr := readEmbeddedXetHelperPayload()
	if payloadErr == nil && len(payload) == 0 {
		// An empty embedded file is no payload, exactly like extraction.
		payloadErr = errXetEmbeddedHelperAbsent
	}
	switch {
	case payloadErr == nil:
		digest := sha256.Sum256(payload)
		if externalErr == nil {
			matches, err := xetHelperFileHasDigest(external, digest)
			switch {
			case err != nil:
				downloadLog.Warn("the installed xet helper could not be verified; using the embedded xet helper",
					"helper", xetHelperExecutableName())
			case matches:
				return external
			default:
				downloadLog.Warn("the installed xet helper does not match the release payload; using the embedded xet helper",
					"helper", xetHelperExecutableName())
			}
		}
		embedded, err := extractXetHelperPayload(payload)
		if err != nil {
			downloadLog.Warn("the embedded xet helper could not be extracted; keeping the HTTP transport",
				"helper", xetHelperExecutableName(),
				"reason", xetEmbeddedHelperErrorSummary(err))
			return ""
		}
		downloadLog.Debug("using the embedded xet helper",
			"helper", xetHelperExecutableName())
		return embedded
	case errors.Is(payloadErr, errXetEmbeddedHelperAbsent):
		if externalErr == nil {
			downloadLog.Info("helper integrity not verified against a release payload",
				"helper", xetHelperExecutableName())
			return external
		}
		level := downloadLog.Warn
		if errors.Is(externalErr, os.ErrNotExist) {
			// A build without the helper is a supported configuration: HTTP.
			level = downloadLog.Debug
		}
		level("xet helper is not usable; keeping the HTTP transport",
			"helper", xetHelperExecutableName(),
			"reason", xetHelperErrorSummary(externalErr))
		return ""
	default:
		downloadLog.Warn("the embedded xet helper could not be extracted; keeping the HTTP transport",
			"helper", xetHelperExecutableName(),
			"reason", xetEmbeddedHelperErrorSummary(payloadErr))
		return ""
	}
}

// newInstalledXetTransport builds the per-run transport for the helper
// installed in helperDir, or returns nil when no usable helper is installed.
//
// proxy is the run's explicit proxy policy (Settings.Proxy). It is applied to
// the helper's private child environment, never to HFDesk's own environment: a
// policy the pinned helper cannot honor is a capability miss with one bounded
// warning, so the file keeps the HTTP transport instead of the helper silently
// connecting directly.
//
// The helper is started exactly once here and the protocol handshake is the
// capability probe, so a returned transport already has a compatible helper
// and its probe needs no second process round trip. Every miss - absent, not
// executable, incompatible protocol, spawn or I/O failure - is a bounded,
// redacted warning and a nil transport: the caller keeps the HTTP path and the
// download never fails because of it. A helper that starts but reports an
// incompatible protocol is a capability miss. A probe error of a class that
// must not be masked (fail-fast, or the caller's cancellation) is returned
// through the transport's probe instead of being converted into a fallback.
//
// The returned transport carries the per-run close owner: Download closes it
// exactly once, after every item goroutine stopped.
func newInstalledXetTransport(ctx context.Context, helperDir string, proxy *ProxyConfig) *xetTransport {
	if ctx == nil {
		ctx = context.Background()
	}
	// The adjacent installed helper is used only when it is the same release
	// as the embedded payload; otherwise the verified embedded copy is used.
	// A build without a payload keeps the adjacent helper unverified.
	exe := selectXetHelperExecutable(helperDir)
	if exe == "" {
		return nil
	}
	// The helper is a separate process: the proxy policy reaches it through
	// its private environment only. An unrepresentable policy keeps the HTTP
	// transport rather than letting the helper take a different route.
	env, limitation, proxyErr := xetHelperProxyEnv(proxy, os.Environ())
	switch {
	case proxyErr != nil:
		downloadLog.Warn("xet helper is not usable with the configured proxy; keeping the HTTP transport",
			"helper", xetHelperExecutableName(),
			"reason", ProxyErrorReason(proxyErr))
		return nil
	case limitation != "":
		downloadLog.Warn("xet helper cannot honor the configured proxy; keeping the HTTP transport",
			"helper", xetHelperExecutableName(),
			"reason", limitation)
		return nil
	}
	client, err := newXetHelperClient(xetHelperClientOptions{
		Executable: exe,
		Env:        env,
	})
	if err != nil {
		downloadLog.Warn("xet helper is not usable; keeping the HTTP transport",
			"helper", xetHelperExecutableName(),
			"reason", xetHelperErrorSummary(err))
		return nil
	}

	capability, probeErr := client.probe(ctx)
	if probeErr != nil || capability != xetHelperCompatible {
		// Never leave a started helper behind when the transport is refused.
		_ = client.Close(context.Background())
	}
	switch {
	case probeErr != nil && (isFailFastError(probeErr) || ctx.Err() != nil):
		return &xetTransport{
			probe: func(context.Context) (xetHelperCapability, error) {
				return xetHelperUnavailable, probeErr
			},
			// A start interrupted by this caller's context says nothing about
			// the helper: the resolver must not memoize it for later items.
			startCancelled: ctx.Err() != nil,
		}
	case probeErr != nil:
		downloadLog.Warn("xet helper failed to start; keeping the HTTP transport",
			"helper", xetHelperExecutableName(),
			"reason", xetHelperErrorSummary(probeErr))
		return nil
	case capability != xetHelperCompatible:
		downloadLog.Warn("xet helper cannot serve this build; keeping the HTTP transport",
			"helper", xetHelperExecutableName(),
			"capability", xetHelperCapabilityName(capability))
		return nil
	}
	return &xetTransport{
		// The probe follows the helper's session: once it failed terminally,
		// a file that has not started yet is a capability miss and keeps the
		// independent HTTP transport. The helper is never restarted here.
		probe: func(context.Context) (xetHelperCapability, error) {
			return client.capability(), nil
		},
		driver: client,
		close:  func() error { return client.Close(context.Background()) },
	}
}

// xetTransportResolver resolves the run's Xet transport lazily. An injected
// transport is already resolved; otherwise the installed helper is started at
// most once per run, so planning, a dry run, a cache hit and an all-HTTP plan
// never start it.
//
// The one outcome never memoized is a start the selection context itself
// cancelled: it describes that item, not the helper, so a later item retries
// with its own context instead of inheriting a poisoned transport. Every other
// outcome is deterministic for the run and cached, including nil (no helper,
// incompatible helper, spawn failure) and a real helper failure such as a
// crash.
type xetTransportResolver struct {
	mu        sync.Mutex
	transport *xetTransport
	resolved  bool
}

func newXetTransportResolver(injected *xetTransport) *xetTransportResolver {
	return &xetTransportResolver{transport: injected, resolved: injected != nil}
}

// resolve returns the run's transport for one item, starting it through start
// only when the run has not resolved one yet.
func (r *xetTransportResolver) resolve(selectionCtx context.Context, start func(context.Context) *xetTransport) *xetTransport {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resolved {
		return r.transport
	}
	t := start(selectionCtx)
	if t != nil && t.startCancelled {
		// Do not memoize: this item's cancellation is not a run verdict.
		return t
	}
	r.transport = t
	r.resolved = true
	return t
}

// resolvedTransport returns the memoized transport, if any. It runs after the
// item goroutines stopped, under the same lock for the race detector.
func (r *xetTransportResolver) resolvedTransport() *xetTransport {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.transport
}
