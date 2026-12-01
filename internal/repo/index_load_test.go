package repo_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// TestIndexLoadedInParallel: a repository with more index files than are
// loaded at the same time opens with every blob where it was, and a damaged
// index file makes opening fail (rather than hang or be skipped).
func TestIndexLoadedInParallel(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	be, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("secret"))
	if err != nil {
		t.Fatal(err)
	}
	const n = 60 // one pack and one index file each
	ids := make([]repo.ID, n)
	for i := range ids {
		data := bytes.Repeat([]byte(fmt.Sprintf("blob %d ", i)), 1000)
		if ids[i], _, err = r.SaveBlob(ctx, repo.DataBlob, data); err != nil {
			t.Fatal(err)
		}
		if err := r.Flush(ctx); err != nil {
			t.Fatal(err)
		}
	}
	want := map[repo.ID]repo.Location{}
	for _, id := range ids {
		l, ok := r.Index().Lookup(repo.BlobHandle{Type: repo.DataBlob, ID: id})
		if !ok {
			t.Fatalf("%s not indexed", id.Short())
		}
		want[id] = l
	}
	r.Close()
	names, _ := be.List(ctx, "index")
	if len(names) < 20 {
		t.Fatalf("%d index files, the test needs more than are loaded at once", len(names))
	}

	r, err = repo.Open(ctx, be, repo.Password("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Index().Len(); got != n {
		t.Fatalf("%d blobs indexed after opening, want %d", got, n)
	}
	for id, l := range want {
		got, ok := r.Index().Lookup(repo.BlobHandle{Type: repo.DataBlob, ID: id})
		if !ok || got != l {
			t.Fatalf("%s: %+v after opening, was %+v", id.Short(), got, l)
		}
		data, err := r.LoadBlob(ctx, repo.DataBlob, id)
		if err != nil || len(data) == 0 {
			t.Fatalf("%s: %v", id.Short(), err)
		}
	}
	r.Close()

	bad := names[len(names)/2]
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(bad)), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := repo.Open(ctx, be, repo.Password("secret")); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), filepath.Base(bad)) {
			t.Fatalf("opening with %s damaged: %v", bad, err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("opening with a damaged index file hangs")
	}
}
