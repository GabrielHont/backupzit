package imaging

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	ntfs "www.velocidex.com/golang/go-ntfs/parser"
)

// ntfsImage makes an NTFS volume with real tools and lets fill write to it.
func ntfsImage(t *testing.T, size int64, fill func(dir string)) *os.File {
	t.Helper()
	for _, tool := range []string{"mkfs.ntfs", "ntfs-3g"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("needs " + tool)
		}
	}
	if os.Getuid() != 0 {
		t.Skip("mounting needs root")
	}
	img, dir := filepath.Join(t.TempDir(), "vol.img"), t.TempDir()
	f, err := os.Create(img)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if out, err := exec.Command("mkfs.ntfs", "-F", "-Q", "-q", img).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ntfs: %v %s", err, out)
	}
	if out, err := exec.Command("ntfs-3g", img, dir).CombinedOutput(); err != nil {
		t.Skipf("ntfs-3g: %v %s", err, out)
	}
	mounted := true
	umount := func() {
		if mounted {
			mounted = false
			if out, err := exec.Command("umount", dir).CombinedOutput(); err != nil {
				t.Errorf("umount: %v %s", err, out)
			}
		}
	}
	defer umount()
	fill(dir)
	umount()
	f, err = os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func hideSystem(t *testing.T, path string) {
	t.Helper()
	// FILE_ATTRIBUTE_HIDDEN|SYSTEM|ARCHIVE
	if err := syscall.Setxattr(path, "system.ntfs_attrib_be", []byte{0, 0, 0, 0x26}, 0); err != nil {
		t.Fatalf("set attributes: %v", err)
	}
}

// volumeBitmap reads $Bitmap, as FSCTL_GET_VOLUME_BITMAP gives it.
func volumeBitmap(t *testing.T, f *os.File) *clusterMap {
	t.Helper()
	v, err := OpenNTFS(f)
	if err != nil {
		t.Fatal(err)
	}
	mft, err := v.ctx.GetMFT(6)
	if err != nil {
		t.Fatal(err)
	}
	rd, err := ntfs.OpenStream(v.ctx, mft, ntfs.ATTR_TYPE_DATA, ntfs.WILDCARD_STREAM_ID, ntfs.WILDCARD_STREAM_NAME)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := f.Stat()
	size := uint64(v.ctx.ClusterSize)
	m := newClusterMap(uint64(st.Size())/size, size)
	if _, err := rd.ReadAt(m.bits, 0); err != nil {
		t.Fatal(err)
	}
	return m
}

func writeRandom(t *testing.T, path string, n int, seed int64) []byte {
	t.Helper()
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSystemFilesLeftOut(t *testing.T) {
	const guid = "{11111111-2222-3333-4444-555555555555}"
	var other []byte
	f := ntfsImage(t, 128<<20, func(dir string) {
		writeRandom(t, filepath.Join(dir, "hiberfil.sys"), 20<<20, 1)
		hideSystem(t, filepath.Join(dir, "hiberfil.sys"))
		writeRandom(t, filepath.Join(dir, "pagefile.sys"), 3<<20, 2) // not hidden: a user's file
		svi := filepath.Join(dir, "System Volume Information")
		if err := os.Mkdir(svi, 0o755); err != nil {
			t.Fatal(err)
		}
		writeRandom(t, filepath.Join(svi, guid+shadowSuffix), 30<<20, 3)
		hideSystem(t, filepath.Join(svi, guid+shadowSuffix))
		writeRandom(t, filepath.Join(svi, "tracking.log"), 2<<20, 4)
		hideSystem(t, filepath.Join(svi, "tracking.log"))
		other = writeRandom(t, filepath.Join(dir, "conta.fdb"), 25<<20, 5)
	})
	m := volumeBitmap(t, f)
	table, err := openFileTable(f)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := table.free("hiberfil.sys", m, hiberHead); err != nil || n != 20<<20-hiberHead {
		t.Fatalf("hiberfil.sys: %d bytes left out, %v", n, err)
	}
	if n, err := table.free("pagefile.sys", m, 0); err == nil {
		t.Fatalf("a file that is not the system's was left out (%d bytes)", n)
	}
	if n, err := table.freeShadowStorage(m); err != nil || n != 30<<20-shadowHead {
		t.Fatalf("shadow storage: %d bytes left out, %v", n, err)
	}
	if _, err := table.free("hiberfil.sys", m, hiberHead); err == nil {
		t.Fatal("clusters already free were accepted again")
	}

	// The image as a backup stores it: the other files must be untouched.
	st, _ := f.Stat()
	img := make([]byte, st.Size())
	if _, err := f.ReadAt(img, 0); err != nil {
		t.Fatal(err)
	}
	m.zeroFree(img, 0)
	v, err := OpenNTFS(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	read := func(p string, n int) []byte {
		rd, size, err := v.ReadFile(p)
		if err != nil || size != int64(n) {
			t.Fatalf("%s: size %d, %v", p, size, err)
		}
		b := new(bytes.Buffer)
		if _, err := b.ReadFrom(rd); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		return b.Bytes()
	}
	if !bytes.Equal(read(`\conta.fdb`, len(other)), other) {
		t.Fatal("another file changed")
	}
	if !bytes.Equal(read(`\hiberfil.sys`, 20<<20), make([]byte, 20<<20)) {
		t.Fatal("hiberfil.sys is still in the image")
	}
	keep := make([]byte, 3<<20)
	rand.New(rand.NewSource(2)).Read(keep)
	if !bytes.Equal(read(`\pagefile.sys`, 3<<20), keep) {
		t.Fatal("the user's file changed")
	}
}

// A file in very many pieces has its place in many file table records: it
// must be read whole or refused, never cut short or filled with zeros.
func TestVeryFragmentedFile(t *testing.T) {
	const pieces = 16000
	want := make([]byte, 0, pieces*4096)
	f := ntfsImage(t, 256<<20, func(dir string) {
		// Fill the volume with one cluster files, delete every other one, and
		// the only room left is single clusters.
		block := make([]byte, 4096)
		files := 0
		for ; ; files++ {
			if os.WriteFile(filepath.Join(dir, fmt.Sprint("f", files)), block, 0o644) != nil {
				break
			}
		}
		for i := 0; i < files; i += 2 {
			if err := os.Remove(filepath.Join(dir, fmt.Sprint("f", i))); err != nil {
				t.Fatal(err)
			}
		}
		for i := range pieces {
			for j := 0; j < len(block); j += 8 {
				binary.LittleEndian.PutUint64(block[j:], uint64(i)<<20|uint64(j)|1<<63)
			}
			want = append(want, block...)
		}
		if err := os.WriteFile(filepath.Join(dir, "frag.mdf"), want, 0o644); err != nil {
			t.Fatalf("%d files: %v", files, err)
		}
		hideSystem(t, filepath.Join(dir, "frag.mdf"))
	})
	v, err := OpenNTFS(f)
	if err != nil {
		t.Fatal(err)
	}
	mft, err := v.open(`\frag.mdf`)
	if err != nil {
		t.Fatal(err)
	}
	ext, err := (&fileTable{v.ctx}).extents(mft)
	if err != nil {
		t.Fatalf("extents: %v", err)
	}
	t.Logf("%d pieces, %d attributes", len(ext), len(ntfs.GetAllVCNs(v.ctx, mft, ntfs.ATTR_TYPE_DATA, ntfs.WILDCARD_STREAM_ID, ntfs.WILDCARD_STREAM_NAME)))
	out := filepath.Join(t.TempDir(), "frag.mdf")
	e, err := v.Stat(`\frag.mdf`)
	if err != nil {
		t.Fatal(err)
	}
	n, err := v.extractFile(e, out)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	got, _ := os.ReadFile(out)
	if !bytes.Equal(got, want) {
		at := 0
		for at < len(got) && at < len(want) && got[at] == want[at] {
			at++
		}
		t.Fatalf("extracted %d bytes, wrong from byte %d of %d: %s", n, at, len(want), fmt.Sprintf("%x", got[at:min(at+16, len(got))]))
	}
}
