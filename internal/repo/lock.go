package repo

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// Repository locks prevent prune from deleting data that a concurrent
// backup or restore relies on. Backups and restores take shared locks;
// prune takes an exclusive lock. A lock that has not been refreshed for
// staleLockAge is ignored (its holder crashed).
const (
	lockRefreshInterval = 5 * time.Minute
	staleLockAge        = 30 * time.Minute
)

type lockFile struct {
	Time      time.Time `json:"time"`
	Exclusive bool      `json:"exclusive"`
	Hostname  string    `json:"hostname"`
	PID       int       `json:"pid"`
}

// Lock is a held repository lock.
type Lock struct {
	prev string // the lock file before the last renewal, removed at the next
	r    *Repository
	name string
	info lockFile
	// written is when the lock was last stored, in Unix nanoseconds (wall
	// clock: it goes on while the computer sleeps).
	written atomic.Int64
	stop    chan struct{}
	done    sync.WaitGroup
	once    sync.Once
}

// ErrLocked is returned when the repository is locked by someone else.
var ErrLocked = errors.New("repository is locked")

// ErrLockLost means the lock could not be refreshed for so long (computer
// asleep, storage unreachable) that others took it for abandoned: data this
// session relies on may be gone, so it must not go on (Unirea fork).
var ErrLockLost = errors.New("the repository lock was lost (computer asleep or storage unreachable for a long time); run again")

// Lock acquires a shared or exclusive lock, waiting up to wait for
// conflicting locks to go away.
func (r *Repository) Lock(ctx context.Context, exclusive bool, wait time.Duration) (*Lock, error) {
	host, _ := os.Hostname()
	deadline := time.Now().Add(wait)
	for {
		l, err := r.tryLock(ctx, exclusive, host)
		if err == nil {
			if err := r.refreshIndex(ctx); err != nil {
				_ = l.Unlock()
				return nil, err
			}
			return l, nil
		}
		if !errors.Is(err, ErrLocked) || wait <= 0 || time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
}

// conflicting returns a description of a live lock that conflicts with
// the requested kind, ignoring ignore.
func (r *Repository) conflicting(ctx context.Context, exclusive bool, ignore string) (string, error) {
	for try := 0; ; try++ {
		c, gone, err := r.conflictingOnce(ctx, exclusive, ignore)
		// A lock that went away between listing and reading may have been
		// renewed under another name: only a list read whole counts.
		if err != nil || c != "" || !gone {
			return c, err
		}
		if try == 9 {
			return "", errors.New("the locks keep changing")
		}
	}
}

func (r *Repository) conflictingOnce(ctx context.Context, exclusive bool, ignore string) (conflict string, gone bool, err error) {
	names, err := r.be.List(ctx, "locks")
	if err != nil {
		return "", false, err
	}
	for _, n := range names {
		if n == ignore {
			continue
		}
		b, err := r.be.Load(ctx, n)
		if errors.Is(err, backend.ErrNotFound) {
			gone = true
			continue
		}
		if err != nil {
			return "", false, fmt.Errorf("read lock %s: %w", n, err) // it may be held
		}
		var lf lockFile
		if json.Unmarshal(b, &lf) != nil {
			continue
		}
		if time.Since(lf.Time) > staleLockAge {
			continue
		}
		if exclusive || lf.Exclusive {
			kind := "shared"
			if lf.Exclusive {
				kind = "exclusive"
			}
			return fmt.Sprintf("%s lock held by %s (pid %d) since %s", kind, lf.Hostname, lf.PID, lf.Time.Local().Format(time.DateTime)), false, nil
		}
	}
	return "", gone, nil
}

func (r *Repository) tryLock(ctx context.Context, exclusive bool, host string) (*Lock, error) {
	if c, err := r.conflicting(ctx, exclusive, ""); err != nil {
		return nil, err
	} else if c != "" {
		return nil, fmt.Errorf("%w: %s", ErrLocked, c)
	}
	l := &Lock{r: r, info: lockFile{Time: time.Now().UTC(), Exclusive: exclusive, Hostname: host, PID: os.Getpid()}, stop: make(chan struct{})}
	l.name = lockName()
	if err := l.write(ctx); err != nil {
		return nil, err
	}
	// Two clients may have checked at the same time; re-check now that our
	// lock is visible and back off if there is a conflict.
	if c, err := r.conflicting(ctx, exclusive, l.name); err != nil || c != "" {
		_ = r.be.Remove(ctx, l.name)
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %s", ErrLocked, c)
	}
	l.written.Store(l.info.Time.UnixNano())
	r.mu.Lock()
	r.locks[l] = struct{}{}
	r.mu.Unlock()
	l.done.Add(1)
	go l.refresh() // #nosec G118 -- background work that outlives the request on purpose
	return l, nil
}

func (l *Lock) write(ctx context.Context) error {
	b, _ := json.Marshal(l.info)
	return l.r.be.Save(ctx, l.name, b)
}

func (l *Lock) refresh() {
	defer l.done.Done()
	t := time.NewTicker(lockRefreshInterval)
	defer t.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-t.C:
			l.renew()
		}
	}
}

// renew stores the lock with the current time, noting first whether others
// took it for abandoned meanwhile.
func (l *Lock) renew() {
	now := time.Now().UTC()
	_ = l.r.lockErr()
	l.info.Time = now
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// Under a new name: some storage (SMB, SFTP) keeps an existing file and
	// still reports success, so the lock looked renewed here and abandoned
	// to everybody else. The file before it stays until the next renewal:
	// whoever listed the locks a moment ago still finds one to read.
	old := l.name
	l.name = lockName()
	if err := l.write(ctx); err != nil {
		_ = l.r.be.Remove(ctx, l.name) // it may have been stored after all
		l.name = old
		return
	}
	l.written.Store(now.UnixNano())
	if l.prev != "" {
		_ = l.r.be.Remove(ctx, l.prev)
	}
	l.prev = old
}

func lockName() string {
	var rnd [8]byte
	_, _ = rand.Read(rnd[:]) // never fails (crypto/rand)
	return fmt.Sprintf("locks/%x", rnd)
}

// lockErr returns ErrLockLost once a lock held by this session was not
// refreshed for staleLockAge.
func (r *Repository) lockErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for l := range r.locks {
		if time.Now().UnixNano()-l.written.Load() > int64(staleLockAge) {
			r.lockLost = true
		}
	}
	if r.lockLost {
		return ErrLockLost
	}
	return nil
}

// Unlock releases the lock. It is safe to call more than once.
func (l *Lock) Unlock() error {
	if l == nil {
		return nil
	}
	first := false
	l.once.Do(func() { first = true })
	if !first {
		return nil
	}
	// What was saved under a lost lock stays suspect. Otherwise a run that
	// failed leaves its uploads listed, so the next one goes on from them
	// instead of uploading them again next to the unknown ones.
	if l.r.lockErr() == nil {
		ictx, icancel := context.WithTimeout(context.Background(), time.Minute)
		l.r.mu.Lock()
		// Uploads still going on end first: what arrives after the lock is
		// gone could be deleted, or missed, by whoever holds it next.
		_ = l.r.waitLocked(ictx, func() bool { return l.r.uploading > 0 })
		_ = l.r.writeIndexLocked(ictx)
		l.r.mu.Unlock()
		icancel()
	}
	close(l.stop)
	l.done.Wait()
	l.r.mu.Lock()
	delete(l.r.locks, l)
	l.r.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if l.prev != "" {
		_ = l.r.be.Remove(ctx, l.prev)
	}
	err := l.r.be.Remove(ctx, l.name)
	if err != nil && strings.Contains(err.Error(), "not found") {
		return nil
	}
	return err
}
