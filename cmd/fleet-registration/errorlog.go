package main

import (
	"errors"
	"log"
	"strings"
	"time"

	"github.com/go-logr/logr"
)

const (
	handshakeErrorPrefix = "http: TLS handshake error"
	errorLogWindow       = time.Minute
	errorLogLines        = 20
	handshakeErrorBytes  = 1024
)

// serverErrorLog sends the HTTP server's own errors to the structured logger.
// A client needs no certificate to fail a handshake, so each window writes at
// most errorLogLines of those, each cut to handshakeErrorBytes. Other errors
// have a budget of their own, which failed handshakes cannot use up.
func serverErrorLog(logger logr.Logger) *log.Logger {
	return log.New(&errorLogWriter{logger: logger}, "", 0)
}

// errorLogWriter needs no lock: log.Logger serializes its writes.
type errorLogWriter struct {
	logger            logr.Logger
	handshakes, other errorLogBudget
}

func (writer *errorLogWriter) Write(line []byte) (int, error) {
	text := strings.TrimSpace(string(line))
	if strings.HasPrefix(text, handshakeErrorPrefix) {
		if suppressed, ok := writer.handshakes.take(time.Now()); ok {
			if len(text) > handshakeErrorBytes {
				text = strings.ToValidUTF8(text[:handshakeErrorBytes], "")
			}
			writer.logger.Info("TLS handshake refused", "error", text, "suppressed", suppressed)
		}
		return len(line), nil
	}
	if suppressed, ok := writer.other.take(time.Now()); ok {
		writer.logger.Error(errors.New(text), "webhook server error", "suppressed", suppressed)
	}
	return len(line), nil
}

type errorLogBudget struct {
	start             time.Time
	lines, suppressed int
}

// take reports whether a line may be written now and, if so, how many were
// dropped since the last one that was.
func (budget *errorLogBudget) take(now time.Time) (int, bool) {
	if now.Sub(budget.start) >= errorLogWindow {
		budget.start, budget.lines = now, 0
	}
	if budget.lines == errorLogLines {
		budget.suppressed++
		return 0, false
	}
	suppressed := budget.suppressed
	budget.lines, budget.suppressed = budget.lines+1, 0
	return suppressed, true
}
