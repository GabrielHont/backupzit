package repo

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
)

// A computer with faulty memory: what is stored must be right or the backup
// must fail, never succeed with data nobody can restore.
func TestFaultyMemory(t *testing.T) {
	ctx := context.Background()
	open := func(pw string) *Repository {
		be, err := backend.Open(ctx, t.TempDir(), backend.Options{})
		if err != nil {
			t.Fatal(err)
		}
		r, err := Init(ctx, be, Password(pw))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	defer func() { afterEncode = nil }()
	data := bytes.Repeat([]byte("factura 2026;"), 9000)
	for _, pw := range []string{"", "a long test password"} {
		// Once: stored again, and reported.
		r, n := open(pw), 0
		afterEncode = func(b []byte) {
			if n++; n == 1 {
				b[len(b)/2] ^= 4
			}
		}
		id, _, err := r.SaveBlob(ctx, DataBlob, data)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if got, err := r.LoadBlob(ctx, DataBlob, id); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("read back: %v", err)
		}
		if r.Stats().WrongInMemory != 1 {
			t.Fatalf("counted %d", r.Stats().WrongInMemory)
		}
		// Every time: the backup fails and says why.
		r = open(pw)
		afterEncode = func(b []byte) { b[len(b)/2] ^= 4 }
		if _, _, err := r.SaveBlob(ctx, DataBlob, bytes.Clone(data)); !errors.Is(err, ErrMemory) {
			t.Fatalf("damaged every time: %v", err)
		}
		if err := r.Flush(ctx); !errors.Is(err, ErrMemory) {
			t.Fatalf("flush after it: %v", err)
		}
		// While it waits in the open pack.
		afterEncode = nil
		r = open(pw)
		if _, _, err := r.SaveBlob(ctx, DataBlob, data); err != nil {
			t.Fatal(err)
		}
		r.pack.buf[len(r.pack.buf)/3] ^= 1
		if err := r.Flush(ctx); !errors.Is(err, ErrMemory) {
			t.Fatalf("damaged in the pack: %v", err)
		}
		if names, _ := r.be.List(ctx, "data"); len(names) != 0 {
			t.Fatal("a damaged pack was uploaded")
		}
	}
}

func BenchmarkSaveBlob(b *testing.B) {
	ctx := context.Background()
	be, err := backend.Open(ctx, b.TempDir(), backend.Options{})
	if err != nil {
		b.Fatal(err)
	}
	r, err := Init(ctx, be, Password("a long test password"))
	if err != nil {
		b.Fatal(err)
	}
	line := []byte("2026-12-23;factura;1234;Popescu;")
	data := make([]byte, 1<<20)
	b.SetBytes(1 << 20)
	for i := range b.N {
		for j := 0; j < len(data); j += len(line) {
			copy(data[j:], line)
			data[j] = byte(i + j*7919>>5)
			data[j+9] = byte((i*31 + j) >> 3)
		}
		data[0], data[1], data[2], data[3] = byte(i), byte(i>>8), byte(i>>16), 1
		if _, _, err := r.SaveBlob(ctx, DataBlob, data); err != nil {
			b.Fatal(err)
		}
	}
}
