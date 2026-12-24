package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
)

type closeCounter struct {
	backend.Backend
	closed atomic.Int32
}

func (c *closeCounter) Close() error {
	c.closed.Add(1)
	return c.Backend.Close()
}

func cachedTestRepo(t *testing.T) (*repo.Repository, *closeCounter) {
	t.Helper()
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	cc := &closeCounter{Backend: be}
	r, err := repo.Init(context.Background(), cc)
	if err != nil {
		t.Fatal(err)
	}
	return r, cc
}

// Unirea fork: a copy in use (a download can last hours) is never closed under its reader: not by
// expiry, not when its agent is removed; it closes when the last use ends.
func TestRepoCacheLeases(t *testing.T) {
	c := newRepoCache()
	r, cc := cachedTestRepo(t)
	old := time.Now().Add(-2 * cacheTTL)
	cr := &cachedRepo{r: r, used: old, active: 1, vols: 1}
	cv := &cachedVolume{v: &imaging.Volume{}, repo: cr, used: old, active: 1}
	c.repos["s3://x"] = cr
	c.vols["snap/3"] = cv

	c.mu.Lock()
	runAll(c.expire())
	c.mu.Unlock()
	if len(c.repos) != 1 || len(c.vols) != 1 || cc.closed.Load() != 0 {
		t.Fatalf("expired while in use: %d repos, %d volumes, %d closes", len(c.repos), len(c.vols), cc.closed.Load())
	}
	// Dropped while in use: gone from the cache at once, closed only when the use ends.
	c.drop("s3://x")
	if len(c.repos) != 0 || len(c.vols) != 0 || cc.closed.Load() != 0 {
		t.Fatalf("drop in use: %d repos, %d volumes, %d closes", len(c.repos), len(c.vols), cc.closed.Load())
	}
	c.release(cv, cr)
	if cc.closed.Load() != 1 {
		t.Fatalf("not closed after the last use: %d", cc.closed.Load())
	}

	// Not in use and old: expiry closes the volume and then its repository.
	r2, cc2 := cachedTestRepo(t)
	cr2 := &cachedRepo{r: r2, used: old, vols: 1}
	c.repos["s3://y"] = cr2
	c.vols["snap/4"] = &cachedVolume{v: &imaging.Volume{}, repo: cr2, used: old}
	c.mu.Lock()
	closers := c.expire()
	c.mu.Unlock()
	runAll(closers)
	if len(c.repos) != 0 || len(c.vols) != 0 || cc2.closed.Load() != 1 {
		t.Fatalf("idle expiry: %d repos, %d volumes, %d closes", len(c.repos), len(c.vols), cc2.closed.Load())
	}
	// A repository whose volume is still cached (and fresh) stays open.
	r3, cc3 := cachedTestRepo(t)
	cr3 := &cachedRepo{r: r3, used: old, vols: 1}
	c.repos["s3://z"] = cr3
	c.vols["snap/5"] = &cachedVolume{v: &imaging.Volume{}, repo: cr3, used: time.Now()}
	c.mu.Lock()
	runAll(c.expire())
	c.mu.Unlock()
	if len(c.repos) != 1 || cc3.closed.Load() != 0 {
		t.Fatalf("repository of a cached volume closed: %d", cc3.closed.Load())
	}
	_ = r3.Close()

	// Two volumes of a dropped repository in use: it closes only after both are closed, whatever
	// the order their requests end in.
	r4, cc4 := cachedTestRepo(t)
	cr4 := &cachedRepo{r: r4, used: time.Now(), active: 2, vols: 2}
	a := &cachedVolume{v: &imaging.Volume{}, repo: cr4, used: time.Now(), active: 1}
	b := &cachedVolume{v: &imaging.Volume{}, repo: cr4, used: time.Now(), active: 1}
	c.repos["s3://w"], c.vols["snap/6"], c.vols["snap/7"] = cr4, a, b
	c.drop("s3://w")
	c.release(b, cr4)
	if cc4.closed.Load() != 0 || cr4.vols != 1 {
		t.Fatalf("closed with a volume still in use: %d closes, %d volumes", cc4.closed.Load(), cr4.vols)
	}
	c.release(a, cr4)
	if cc4.closed.Load() != 1 || cr4.vols != 0 {
		t.Fatalf("after both: %d closes, %d volumes", cc4.closed.Load(), cr4.vols)
	}
}

// Unirea fork: at most maxIdleVolumes volumes stay open while nobody uses them; the least recently
// used go first, volumes in use never, and the repository stays open while it still has volumes.
func TestRepoCacheTrimIdle(t *testing.T) {
	c := newRepoCache()
	r, cc := cachedTestRepo(t)
	now := time.Now()
	cr := &cachedRepo{r: r, used: now}
	c.repos["s3://x"] = cr
	add := func(key string, ago time.Duration, active int) *cachedVolume {
		v := &cachedVolume{v: &imaging.Volume{}, repo: cr, used: now.Add(-ago), active: active}
		cr.vols++
		cr.active += active
		c.vols[key] = v
		return v
	}
	inUse := add("snap/old-in-use", 9*time.Minute, 1)
	for i := range maxIdleVolumes + 2 {
		add(fmt.Sprintf("snap/%d", i), time.Duration(i)*time.Minute, 0)
	}
	c.mu.Lock()
	closers := c.expire()
	c.mu.Unlock()
	runAll(closers)
	if len(c.vols) != maxIdleVolumes+1 {
		t.Fatalf("%d volumes left, want %d idle and the one in use", len(c.vols), maxIdleVolumes)
	}
	if _, ok := c.vols["snap/old-in-use"]; !ok {
		t.Fatal("the volume in use was closed")
	}
	for i := range maxIdleVolumes + 2 {
		_, ok := c.vols[fmt.Sprintf("snap/%d", i)]
		if want := i < maxIdleVolumes; ok != want {
			t.Fatalf("snap/%d cached=%v, want %v (newest kept)", i, ok, want)
		}
	}
	if cr.vols != maxIdleVolumes+1 || cc.closed.Load() != 0 {
		t.Fatalf("repository: %d volumes counted, %d closes", cr.vols, cc.closed.Load())
	}

	// When the request ends, its volume (now the newest idle one) stays and the oldest idle goes.
	c.release(inUse, cr)
	if _, ok := c.vols["snap/old-in-use"]; !ok || len(c.vols) != maxIdleVolumes {
		t.Fatalf("after release: %d volumes, released one kept=%v", len(c.vols), ok)
	}
	if _, ok := c.vols[fmt.Sprintf("snap/%d", maxIdleVolumes-1)]; ok {
		t.Fatal("the oldest idle volume was kept")
	}
	_ = r.Close()
}

// Unirea fork: a repository stays open for as long as the request that asked
// for it, however long its download takes.
func TestRepoOpenDuringRequest(t *testing.T) {
	c := newRepoCache()
	r, cc := cachedTestRepo(t)
	c.repos["s3://x"] = &cachedRepo{r: r, used: time.Now()}
	ctx, end := context.WithCancel(context.Background())
	if got, err := c.repo(ctx, Target{}, "s3://x"); err != nil || got != r {
		t.Fatal(got, err)
	}
	state := func() (open int) {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, cr := range c.repos {
			cr.used = time.Now().Add(-2 * cacheTTL)
		}
		runAll(c.expire())
		return len(c.repos)
	}
	if state() != 1 || cc.closed.Load() != 0 {
		t.Fatal("closed while the request reads from it")
	}
	end()
	for i := 0; state() != 0; i++ {
		if i > 200 {
			t.Fatal("still open after the request ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cc.closed.Load() != 1 {
		t.Fatalf("closed %d times", cc.closed.Load())
	}
}

// Unirea fork: the first visit after a pause does not get the repository of
// the visit before, whose index does not know the backups made meanwhile
// (a firm, 24 December 2026: "block map not found in index").
func TestRepoOpenedAgainAfterPause(t *testing.T) {
	c := newRepoCache()
	r, cc := cachedTestRepo(t)
	old := time.Now().Add(-2 * cacheTTL)
	cr := &cachedRepo{r: r, used: old, vols: 1}
	c.repos["s3://x"] = cr
	c.vols["snap/1003"] = &cachedVolume{v: &imaging.Volume{}, repo: cr, used: old}
	// A local target cannot be opened by the console, so this error says that
	// it tried to open the repository again instead of using the old one.
	if got, err := c.openRepo(context.Background(), Target{Kind: "local"}, "s3://x", true); !errors.Is(err, ErrBrowseLocal) {
		t.Fatalf("got the old repository (%v), error %v", got == cr, err)
	}
	if cc.closed.Load() != 1 || cr.vols != 0 || len(c.vols) != 0 {
		t.Fatalf("%d closes, %d volumes counted, %d cached", cc.closed.Load(), cr.vols, len(c.vols))
	}
}
