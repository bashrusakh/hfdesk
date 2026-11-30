// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bashrusakh/hfdesk/internal/logging"
	"github.com/gorilla/websocket"
)

// installTestLogPipeline swaps the default logger for a fresh ring-backed
// pipeline so WARN records can be inspected, restoring the previous default on
// cleanup. It does not use logging.Install, which would set the unexported
// process-wide default pipeline that package server tests cannot reset (and
// which TestRuntimeEndpointsWithoutPipeline asserts stays nil).
func installTestLogPipeline(t *testing.T) *logging.Pipeline {
	t.Helper()
	previous := slog.Default()
	p, err := logging.New(logging.Options{})
	if err != nil {
		t.Fatalf("logging.New: %v", err)
	}
	slog.SetDefault(p.Logger())
	t.Cleanup(func() {
		_ = p.Close()
		slog.SetDefault(previous)
	})
	return p
}

// wsWarnRecords returns the WARN records tagged with the "websocket" component.
func wsWarnRecords(p *logging.Pipeline) []logging.Record {
	records, _ := p.Records(0, logging.OldestFirst)
	var warns []logging.Record
	for _, rec := range records {
		if rec.Level == slog.LevelWarn && rec.Component == "websocket" {
			warns = append(warns, rec)
		}
	}
	return warns
}

// resetWSUpgradeWarnGate resets the rate-limit gate so each test starts
// independent of any warning another test may have emitted.
func resetWSUpgradeWarnGate() {
	wsUpgradeWarn = wsUpgradeWarnGate{}
}

func TestHandleWebSocketMissingUpgradeWarns(t *testing.T) {
	resetWSUpgradeWarnGate()
	s := newTestServer(t)
	p := installTestLogPipeline(t)

	req := httptest.NewRequest(http.MethodGet, "/api/ws", nil)
	w := httptest.NewRecorder()
	s.handleWebSocket(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
	if got := w.Body.String(); got != "Bad Request\n" {
		t.Fatalf("body = %q, want %q", got, "Bad Request\n")
	}

	warns := wsWarnRecords(p)
	if len(warns) != 1 {
		t.Fatalf("warn records = %d, want 1: %+v", len(warns), warns)
	}

	msg := warns[0].Message
	for _, want := range []string{
		"upgrade headers",
		"reverse proxy",
		"Upgrade",
		"Connection",
		"HTTP/1.1",
		"Host",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("warn message missing %q: %q", want, msg)
		}
	}
}

func TestHandleWebSocketMissingUpgradeRateLimited(t *testing.T) {
	resetWSUpgradeWarnGate()
	s := newTestServer(t)
	p := installTestLogPipeline(t)

	const attempts = 5
	for i := 0; i < attempts; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/ws", nil)
		w := httptest.NewRecorder()
		s.handleWebSocket(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("attempt %d: status = %d, want %d", i, w.Code, http.StatusBadRequest)
		}
	}

	if warns := wsWarnRecords(p); len(warns) != 1 {
		t.Fatalf("warn records across %d attempts = %d, want 1: %+v", attempts, len(warns), warns)
	}
}

func TestHandleWebSocketSuccessfulUpgradeNoWarn(t *testing.T) {
	resetWSUpgradeWarnGate()
	s := newTestServer(t)
	p := installTestLogPipeline(t)

	// A real upgrade hijacks the connection, so it needs an httptest.Server
	// and a running hub (handleWebSocket blocks on register).
	go s.wsHub.Run()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/ws", s.handleWebSocket)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/ws"
	conn, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade status = %d, want %d", resp.StatusCode, http.StatusSwitchingProtocols)
	}
	// Close our end so the server-side read/write pumps unwind.
	conn.Close()

	if warns := wsWarnRecords(p); len(warns) != 0 {
		t.Fatalf("unexpected warn records on successful upgrade: %+v", warns)
	}
}
