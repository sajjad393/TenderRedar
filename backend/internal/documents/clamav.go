// Package documents handles everything that happens to a notice *after* it is
// discovered: fetching the file, scanning it, extracting text, and deciding
// whether we are allowed to host a copy at all.
package documents

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// ErrScannerUnavailable means we could not get a verdict. Callers must treat
// this as "unknown", never as "clean": the file stays unservable.
var ErrScannerUnavailable = errors.New("documents: virus scanner unavailable")

// ScanResult is a scanner verdict.
type ScanResult struct {
	Clean     bool
	Signature string // e.g. "Eicar-Test-Signature" when infected
	// Skipped means no scanner ran. It is never produced by ClamAV; only by the
	// development scanner below, and it is recorded as scan_status='skipped' so
	// the absence of a verdict stays visible in the database.
	Skipped bool
}

// Scanner is the seam used by tests and by the service.
type Scanner interface {
	Scan(ctx context.Context, body []byte) (ScanResult, error)
}

// ClamAV speaks the clamd INSTREAM protocol. We deliberately do not use the
// clamdscan binary: a TCP client has no shell, no temp files and a hard
// deadline, which matters because the bytes being scanned come from the
// internet.
type ClamAV struct {
	Addr    string // host:port of clamd (usually 127.0.0.1:3310)
	Timeout time.Duration
}

func NewClamAV(addr string, timeout time.Duration) *ClamAV {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &ClamAV{Addr: addr, Timeout: timeout}
}

// chunkSize is the INSTREAM chunk size. 8 KiB keeps memory flat on a 25 MiB
// PDF and matches what clamd expects in practice.
const chunkSize = 8 << 10

func (c *ClamAV) Scan(ctx context.Context, body []byte) (ScanResult, error) {
	if c.Addr == "" {
		return ScanResult{}, ErrScannerUnavailable
	}

	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", c.Addr)
	if err != nil {
		return ScanResult{}, fmt.Errorf("%w: %v", ErrScannerUnavailable, err)
	}
	defer conn.Close()

	deadline := time.Now().Add(c.Timeout)
	if err := conn.SetDeadline(deadline); err != nil {
		return ScanResult{}, err
	}

	if _, err := conn.Write([]byte("zINSTREAM\x00")); err != nil {
		return ScanResult{}, fmt.Errorf("%w: handshake: %v", ErrScannerUnavailable, err)
	}

	// INSTREAM framing: 4-byte big-endian length + bytes, terminated by a
	// zero-length chunk.
	var lenBuf [4]byte
	for off := 0; off < len(body); off += chunkSize {
		end := off + chunkSize
		if end > len(body) {
			end = len(body)
		}
		chunk := body[off:end]
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(chunk)))
		if _, err := conn.Write(lenBuf[:]); err != nil {
			return ScanResult{}, fmt.Errorf("%w: write: %v", ErrScannerUnavailable, err)
		}
		if _, err := conn.Write(chunk); err != nil {
			return ScanResult{}, fmt.Errorf("%w: write: %v", ErrScannerUnavailable, err)
		}
	}
	binary.BigEndian.PutUint32(lenBuf[:], 0)
	if _, err := conn.Write(lenBuf[:]); err != nil {
		return ScanResult{}, fmt.Errorf("%w: terminate: %v", ErrScannerUnavailable, err)
	}

	line, err := bufio.NewReader(conn).ReadString('\x00')
	if err != nil && !errors.Is(err, io.EOF) {
		return ScanResult{}, fmt.Errorf("%w: read verdict: %v", ErrScannerUnavailable, err)
	}
	return parseVerdict(strings.TrimRight(line, "\x00"))
}

// parseVerdict understands clamd's answers:
//
//	"stream: OK"                          -> clean
//	"stream: Eicar-Test-Signature FOUND"  -> infected
//	"INSTREAM size limit exceeded. ERROR" -> scanner refused
func parseVerdict(v string) (ScanResult, error) {
	v = strings.TrimSpace(v)
	switch {
	case v == "":
		return ScanResult{}, fmt.Errorf("%w: empty verdict", ErrScannerUnavailable)
	case strings.HasSuffix(v, "OK"):
		return ScanResult{Clean: true}, nil
	case strings.HasSuffix(v, "FOUND"):
		sig := strings.TrimSuffix(v, " FOUND")
		sig = strings.TrimPrefix(sig, "stream: ")
		return ScanResult{Clean: false, Signature: strings.TrimSpace(sig)}, nil
	default:
		// "ERROR" or anything unrecognised: fail closed.
		return ScanResult{}, fmt.Errorf("%w: %s", ErrScannerUnavailable, v)
	}
}

// DisabledScanner is the explicit "no scanner configured" implementation. It
// fails closed: every document stays unverified and therefore unservable,
// which is the correct behaviour for a deployment that has not installed a
// scanner yet.
type DisabledScanner struct{}

func (DisabledScanner) Scan(context.Context, []byte) (ScanResult, error) {
	return ScanResult{}, fmt.Errorf("%w: no scanner configured", ErrScannerUnavailable)
}

// SkippedScanner satisfies the interface when the operator has explicitly
// accepted the risk on a machine with no scanner (ALLOW_UNSCANNED_DOCUMENTS).
// It reports Clean + Skipped, which the service stores as scan_status='skipped'.
type SkippedScanner struct{}

func (SkippedScanner) Scan(context.Context, []byte) (ScanResult, error) {
	return ScanResult{Clean: true, Skipped: true}, nil
}
