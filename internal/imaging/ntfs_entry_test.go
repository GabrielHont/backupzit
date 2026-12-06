package imaging

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Unirea fork: files listed in a real NTFS volume are read through their MFT record, without
// walking the path again. The volume is made with mkntfs and ntfscp (ntfs-3g), when present.
func TestReadEntryOnNTFS(t *testing.T) {
	mkntfs, err1 := exec.LookPath("mkntfs")
	ntfscp, err2 := exec.LookPath("ntfscp")
	if err1 != nil || err2 != nil {
		t.Skip("mkntfs and ntfscp (ntfs-3g) are not installed")
	}
	dir := t.TempDir()
	img := filepath.Join(dir, "vol.ntfs")
	if err := os.WriteFile(img, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(img, 8<<20); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(mkntfs, "-F", "-Q", "-q", img).CombinedOutput(); err != nil { // #nosec G204 -- test tools
		t.Fatalf("mkntfs: %v %s", err, out)
	}
	files := map[string]string{"bilant.txt": "bilanț 2026", "factura.txt": strings.Repeat("factura ", 5000), "gol.txt": ""}
	for name, content := range files {
		src := filepath.Join(dir, name)
		if err := os.WriteFile(src, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(ntfscp, img, src, name).CombinedOutput(); err != nil { // #nosec G204 -- test tools
			t.Fatalf("ntfscp %s: %v %s", name, err, out)
		}
	}
	f, err := os.Open(img) // #nosec G304 -- the test's own image
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	v, err := OpenNTFS(f)
	if err != nil {
		t.Fatal(err)
	}
	list, err := v.List(`\`)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, e := range list {
		want, ok := files[e.Name]
		if !ok {
			continue
		}
		seen++
		if e.MFT <= 0 {
			t.Errorf("%s: no MFT record from the listing", e.Name)
		}
		r, err := v.ReadEntry(e)
		if err != nil {
			t.Fatalf("%s: %v", e.Name, err)
		}
		got, err := io.ReadAll(r)
		if err != nil || string(got) != want {
			t.Errorf("%s: read %d bytes, %v", e.Name, len(got), err)
		}
		// The same file found by its path, as before.
		r2, size, err := v.ReadFile(e.Path)
		if err != nil || size != int64(len(want)) {
			t.Fatalf("%s by path: %d %v", e.Name, size, err)
		}
		if got2, _ := io.ReadAll(r2); string(got2) != want {
			t.Errorf("%s by path differs", e.Name)
		}
	}
	if seen != len(files) {
		t.Fatalf("listed %d of %d files: %+v", seen, len(files), list)
	}
}
