package documents

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// fakeClamd speaks just enough of INSTREAM to test the client. It asserts the
// framing on the way in — a client that gets the framing wrong would hang or
// silently scan a truncated file, which is worse than failing loudly.
func fakeClamd(t *testing.T, verdict string) (addr string, received *[]byte) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })

	got := make([]byte, 0, 64)
	received = &got
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		cmd, err := r.ReadString('\x00')
		if err != nil {
			t.Errorf("handshake read: %v", err)
			return
		}
		if cmd != "zINSTREAM\x00" {
			t.Errorf("handshake = %q, want zINSTREAM", cmd)
			return
		}
		for {
			var size uint32
			if err := binary.Read(r, binary.BigEndian, &size); err != nil {
				t.Errorf("chunk size: %v", err)
				return
			}
			if size == 0 {
				break
			}
			chunk := make([]byte, size)
			if _, err := io.ReadFull(r, chunk); err != nil {
				t.Errorf("chunk body: %v", err)
				return
			}
			got = append(got, chunk...)
		}
		_, _ = conn.Write([]byte(verdict + "\x00"))
	}()
	return ln.Addr().String(), received
}

func TestClamAVClean(t *testing.T) {
	addr, received := fakeClamd(t, "stream: OK")
	c := NewClamAV(addr, 5*time.Second)

	// Bigger than one chunk, to exercise the loop.
	body := make([]byte, 20<<10)
	for i := range body {
		body[i] = byte(i)
	}
	res, err := c.Scan(context.Background(), body)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if !res.Clean {
		t.Fatal("expected clean")
	}
	if len(*received) != len(body) {
		t.Fatalf("clamd received %d bytes, sent %d — framing bug", len(*received), len(body))
	}
	for i := range body {
		if (*received)[i] != body[i] {
			t.Fatalf("payload corrupted at byte %d", i)
		}
	}
}

func TestClamAVInfected(t *testing.T) {
	addr, _ := fakeClamd(t, "stream: Eicar-Test-Signature FOUND")
	c := NewClamAV(addr, 5*time.Second)

	res, err := c.Scan(context.Background(), []byte("X5O!P%@AP"))
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.Clean {
		t.Fatal("expected infected")
	}
	if res.Signature != "Eicar-Test-Signature" {
		t.Fatalf("signature = %q", res.Signature)
	}
}

func TestClamAVScannerErrorFailsClosed(t *testing.T) {
	addr, _ := fakeClamd(t, "INSTREAM size limit exceeded. ERROR")
	c := NewClamAV(addr, 5*time.Second)

	res, err := c.Scan(context.Background(), []byte("x"))
	if !errors.Is(err, ErrScannerUnavailable) {
		t.Fatalf("error = %v, want ErrScannerUnavailable", err)
	}
	if res.Clean {
		t.Fatal("an ERROR verdict must never be reported as clean")
	}
}

func TestClamAVUnreachable(t *testing.T) {
	c := NewClamAV("127.0.0.1:1", 2*time.Second)
	if _, err := c.Scan(context.Background(), []byte("x")); !errors.Is(err, ErrScannerUnavailable) {
		t.Fatalf("error = %v, want ErrScannerUnavailable", err)
	}
}

func TestClamAVNoAddress(t *testing.T) {
	if _, err := NewClamAV("", 0).Scan(context.Background(), nil); !errors.Is(err, ErrScannerUnavailable) {
		t.Fatalf("error = %v, want ErrScannerUnavailable", err)
	}
}

func TestParsedVerdicts(t *testing.T) {
	cases := []struct {
		in    string
		clean bool
		want  error
	}{
		{"stream: OK", true, nil},
		{"/var/tmp/stream: Win.Trojan.Agent FOUND", false, nil},
		{"stream: ERROR", false, ErrScannerUnavailable},
		{"", false, ErrScannerUnavailable},
	}
	for _, c := range cases {
		got, err := parseVerdict(c.in)
		if c.want != nil {
			if !errors.Is(err, c.want) {
				t.Fatalf("%q: err = %v", c.in, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q: unexpected err %v", c.in, err)
		}
		if got.Clean != c.clean {
			t.Fatalf("%q: clean = %v", c.in, got.Clean)
		}
	}
}
