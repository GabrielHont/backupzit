package repo

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
)

// flipped gives wrong bytes for one pack, whose size is right: damage only a
// read can find.
type flipped struct {
	backend.Backend
	pack string
}

func (f *flipped) LoadRange(ctx context.Context, name string, off int64, n int) ([]byte, error) {
	b, err := f.Backend.LoadRange(ctx, name, off, n)
	if err == nil && f.pack != "" && strings.HasSuffix(name, f.pack) {
		b = bytes.Clone(b)
		b[len(b)/2] ^= 0xff
	}
	return b, err
}

// A blob found damaged is stored again when the backup has it, and the good
// copy is the one read from then on, by later sessions too.
func TestUnreadableBlobStoredAgain(t *testing.T) {
	ctx := context.Background()
	local, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	be := &flipped{Backend: local}
	r, err := Init(ctx, be, Password("proba"))
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("contabilitate "), 5000)
	id, isNew, err := r.SaveBlob(ctx, TreeBlob, data)
	if err != nil || !isNew || r.Flush(ctx) != nil {
		t.Fatal(isNew, err)
	}
	h := BlobHandle{Type: TreeBlob, ID: id}
	loc, _ := r.Index().Lookup(h)
	be.pack = loc.Pack.String()

	if _, isNew, _ := r.SaveBlob(ctx, TreeBlob, data); isNew {
		t.Fatal("stored again before anyone read it")
	}
	if _, err := r.LoadBlob(ctx, TreeBlob, id); err == nil {
		t.Fatal("damage not seen")
	}
	if r.Known(h) {
		t.Fatal("still counted as stored")
	}
	if _, isNew, err := r.SaveBlob(ctx, TreeBlob, data); err != nil || !isNew {
		t.Fatalf("not stored again: %v", err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := r.LoadBlob(ctx, TreeBlob, id); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the good copy is not read: %v", err)
	}
	later, err := Open(ctx, be, Password("proba"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := later.LoadBlob(ctx, TreeBlob, id); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("a later session: %v", err)
	}
}
