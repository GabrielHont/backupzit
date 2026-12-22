package archiver_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// A database a program keeps open changes in place: same size, and on Windows
// the same time until it is closed. Its new contents must be backed up.
func TestOpenDatabaseReadAgain(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("secret"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	dir := t.TempDir()
	at := time.Now().Add(-time.Hour)
	write := func(name, data string) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	write("CONT_BAZA.FDB", "ianuarie 1")
	write("factura.txt", "neschimbat")
	run := func() repo.SnapshotStats {
		sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{dir}, Hostname: "pc"})
		if err != nil {
			t.Fatal(err)
		}
		return sn.Stats
	}
	run()
	write("CONT_BAZA.FDB", "ianuarie 2")
	st := run()
	if !r.Index().Has(repo.BlobHandle{Type: repo.DataBlob, ID: repo.Hash([]byte("ianuarie 2"))}) {
		t.Fatal("the backup kept the old contents of the database")
	}
	if st.FilesSkipped != 1 {
		t.Fatalf("%d unchanged files skipped, not 1", st.FilesSkipped)
	}
}
