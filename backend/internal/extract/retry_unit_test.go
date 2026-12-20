package extract

import (
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

// The retry schedule is the only thing standing between a flaky upstream and a
// human being paged, so the exact numbers are pinned here.
func TestRetryBackoffDoublesAndCaps(t *testing.T) {
	cases := map[int]time.Duration{
		0:  2 * time.Minute,
		1:  2 * time.Minute,
		2:  4 * time.Minute,
		3:  8 * time.Minute,
		4:  16 * time.Minute,
		5:  30 * time.Minute, // 32 would exceed the cap
		9:  30 * time.Minute,
		99: 30 * time.Minute,
	}
	for attempt, want := range cases {
		if got := retryBackoff(attempt); got != want {
			t.Errorf("retryBackoff(%d) = %s, want %s", attempt, got, want)
		}
	}
}

func TestIsTransientSeparatesFlakesFromConfigErrors(t *testing.T) {
	transient := []error{
		fmt.Errorf("fetch https://example.pk: context deadline exceeded"),
		errors.New("dial tcp: connection refused"),
		errors.New("unexpected status 503 Service Unavailable"),
		errors.New("read tcp: connection reset by peer"),
		&net.OpError{Op: "read", Err: &timeoutErr{}},
	}
	for _, err := range transient {
		if !isTransient(err) {
			t.Errorf("%v should be retried", err)
		}
	}

	permanent := []error{
		nil,
		fmt.Errorf("%w: item_selector matched nothing", ErrInvalid),
		fmt.Errorf("%w: page needs a JavaScript renderer", ErrNeedsRenderer),
		fmt.Errorf("%w: https://x.pk is not on the registered domain example.pk", ErrInvalid),
		errors.New("robots.txt disallows /tenders"),
		errors.New("page fetched but no records were extracted"),
		errors.New("unexpected status 404 Not Found"),
		errors.New("cancelled by operator"),
	}
	for _, err := range permanent {
		if isTransient(err) {
			t.Errorf("%v must not be retried automatically", err)
		}
	}
}

// A truncated export is worse than a refused one: the file looks complete.
func TestExportCapConstants(t *testing.T) {
	if maxExportRows != 20000 {
		t.Fatalf("maxExportRows = %d, want 20000", maxExportRows)
	}
	if maxJobAttempts != 3 {
		t.Fatalf("maxJobAttempts = %d, want 3", maxJobAttempts)
	}
}

func TestExportTooLargeErrorMessageSaysWhatToDo(t *testing.T) {
	err := &ExportTooLargeError{Matched: 34081, MaxRows: 20000}
	msg := err.Error()
	for _, want := range []string{"34081", "20000", "narrow your filters"} {
		if !contains(msg, want) {
			t.Errorf("message %q is missing %q", msg, want)
		}
	}
	if !errors.Is(err, ErrExportTooLarge) {
		t.Fatal("ExportTooLargeError must unwrap to ErrExportTooLarge so the API can map it")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

type timeoutErr struct{}

func (*timeoutErr) Error() string   { return "i/o timeout" }
func (*timeoutErr) Timeout() bool   { return true }
func (*timeoutErr) Temporary() bool { return true }
