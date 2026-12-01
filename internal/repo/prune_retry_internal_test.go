package repo

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// cutBackend fails the first fails range reads the way a cut connection does.
type cutBackend struct {
	backend.Backend
	fails, calls int
	err          error
}

func (c *cutBackend) LoadRange(_ context.Context, _ string, _ int64, n int) ([]byte, error) {
	c.calls++
	if c.calls <= c.fails {
		return nil, c.err
	}
	return make([]byte, n), nil
}

func TestLoadRangeRetry(t *testing.T) {
	repackRetryWait = time.Millisecond
	defer func() { repackRetryWait = 2 * time.Second }()
	ctx := context.Background()

	cut := &cutBackend{fails: 2, err: io.ErrUnexpectedEOF}
	if b, err := loadRangeRetry(ctx, cut, "data/x", 0, 8); err != nil || len(b) != 8 || cut.calls != 3 {
		t.Fatalf("two cuts then a read: %d bytes, err %v, %d calls", len(b), err, cut.calls)
	}
	cut = &cutBackend{fails: 99, err: io.ErrUnexpectedEOF}
	if _, err := loadRangeRetry(ctx, cut, "data/x", 0, 8); !errors.Is(err, io.ErrUnexpectedEOF) || cut.calls != repackReadTries {
		t.Fatalf("always cut: err %v after %d calls, want %d", err, cut.calls, repackReadTries)
	}
	gone := &cutBackend{fails: 99, err: backend.ErrNotFound}
	if _, err := loadRangeRetry(ctx, gone, "data/x", 0, 8); !errors.Is(err, backend.ErrNotFound) || gone.calls != 1 {
		t.Fatalf("missing pack: err %v after %d calls, want no retry", err, gone.calls)
	}
}
