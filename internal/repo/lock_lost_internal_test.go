package repo

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// A lock not refreshed for too long (computer asleep) was free for others to
// take: neither a backup nor a prune may finish on it.
func TestLostLock(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := Init(ctx, be, Password("secret"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, _, err := r.SaveBlob(ctx, DataBlob, []byte("left over")); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	l, err := r.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	l.written.Store(time.Now().Add(-staleLockAge - time.Minute).UnixNano())
	if _, err := r.Prune(ctx, PruneOptions{}); !errors.Is(err, ErrLockLost) {
		t.Fatalf("prune: %v", err)
	}
	if packs, err := r.ListPacks(ctx); err != nil || len(packs) != 1 {
		t.Fatalf("%d packs left, %v", len(packs), err)
	}
	_ = l.Unlock()
	if _, err := r.SaveSnapshot(ctx, &Snapshot{}); !errors.Is(err, ErrLockLost) {
		t.Fatalf("snapshot: %v", err)
	}
}

// keepsFirst is storage where saving over a file does nothing and reports no
// error (SMB).
type keepsFirst struct{ backend.Backend }

func (b keepsFirst) Save(ctx context.Context, name string, data []byte) error {
	if _, err := b.Size(ctx, name); err == nil {
		return nil
	}
	return b.Backend.Save(ctx, name, data)
}

func TestLockRenewalIsSeenByOthers(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := Init(ctx, keepsFirst{be}, Password("secret"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	l, err := r.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	l.info.Time = time.Now().Add(-staleLockAge - time.Minute)
	if err := be.Remove(ctx, l.name); err != nil {
		t.Fatal(err)
	}
	if err := l.write(ctx); err != nil {
		t.Fatal(err)
	}
	l.renew()
	if c, err := r.conflicting(ctx, true, ""); err != nil || c == "" {
		t.Fatalf("the renewed lock is not seen: %q, %v", c, err)
	}
	if err := l.Unlock(); err != nil {
		t.Fatal(err)
	}
	if left, err := be.List(ctx, "locks"); err != nil || len(left) != 0 {
		t.Fatalf("locks left: %v, %v", left, err)
	}
}

// renewsBetween renews a lock right after the locks were listed.
type renewsBetween struct {
	backend.Backend
	renew func()
}

func (b *renewsBetween) List(ctx context.Context, prefix string) ([]string, error) {
	names, err := b.Backend.List(ctx, prefix)
	if f := b.renew; f != nil && prefix == "locks" {
		b.renew = nil
		f()
	}
	return names, err
}

func TestRenewedLockIsNotMissedWhileListing(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	be, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := Init(ctx, be, Password("secret"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	l, err := r.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	be2, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	rb := &renewsBetween{Backend: be2}
	other, err := Open(ctx, rb, Password("secret"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	for range 3 {
		rb.renew = l.renew
		if got, err := other.Lock(ctx, true, 0); err == nil {
			_ = got.Unlock()
			t.Fatal("an exclusive lock was given while a backup held one")
		}
	}
	// The same when the lock file itself is replaced at once.
	rb.renew = func() { l.renew(); _ = be.Remove(ctx, l.prev); l.prev = "" }
	if c, err := other.conflicting(ctx, true, ""); err != nil || c == "" {
		t.Fatalf("missed the lock: %q, %v", c, err)
	}
	if err := l.Unlock(); err != nil {
		t.Fatal(err)
	}
	if left, err := be.List(ctx, "locks"); err != nil || len(left) != 0 {
		t.Fatalf("locks left: %v, %v", left, err)
	}
}
