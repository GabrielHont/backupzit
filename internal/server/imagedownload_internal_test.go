package server

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/imaging"
)

// fakeVolume is a file system inside an image. Its names ignore case, as NTFS does, and keep the
// spelling they were stored with.
type fakeVolume struct {
	files    map[string]string // path → content
	dirs     map[string]bool
	broken   map[string]bool // reading fails at once
	cutAt    map[string]int  // reading fails after n bytes
	shortAt  map[string]int  // reading ends (EOF) after n bytes, short of the size
	badList  map[string]bool // listing fails
	extra    map[string][]imaging.Entry
	listings int
}

func (f *fakeVolume) find(p string) string {
	p = imaging.CleanPath(p)
	for k := range f.dirs {
		if strings.EqualFold(k, p) {
			return k
		}
	}
	for k := range f.files {
		if strings.EqualFold(k, p) {
			return k
		}
	}
	return p
}

func (f *fakeVolume) Stat(p string) (imaging.Entry, error) {
	p = f.find(p)
	name := p[strings.LastIndex(p, `\`)+1:]
	if p == `\` || f.dirs[p] {
		return imaging.Entry{Name: name, Path: p, IsDir: true}, nil
	}
	if c, ok := f.files[p]; ok {
		return imaging.Entry{Name: name, Path: p, Size: int64(len(c))}, nil
	}
	return imaging.Entry{}, fmt.Errorf("%s: not found", p)
}

func (f *fakeVolume) List(dir string) ([]imaging.Entry, error) {
	f.listings++
	dir = f.find(dir)
	if f.badList[dir] {
		return nil, errors.New("index damaged")
	}
	var out []imaging.Entry
	child := func(p string) bool {
		parent := p[:strings.LastIndex(p, `\`)]
		if parent == "" {
			parent = `\`
		}
		return parent == dir && p != `\`
	}
	for p := range f.dirs {
		if child(p) {
			e, _ := f.Stat(p)
			out = append(out, e)
		}
	}
	for p := range f.files {
		if child(p) {
			e, _ := f.Stat(p)
			out = append(out, e)
		}
	}
	out = append(out, f.extra[dir]...)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

type cutReader struct {
	r   io.Reader
	n   int
	err error
}

func (c *cutReader) Read(b []byte) (int, error) {
	if c.n <= 0 {
		return 0, c.err
	}
	if len(b) > c.n {
		b = b[:c.n]
	}
	n, err := c.r.Read(b)
	c.n -= n
	return n, err
}

func (f *fakeVolume) ReadEntry(e imaging.Entry) (io.Reader, error) {
	p := f.find(e.Path)
	if f.broken[p] {
		return nil, errors.New("stream missing")
	}
	c, ok := f.files[p]
	if !ok {
		return nil, fmt.Errorf("%s: not found", p)
	}
	if n, ok := f.cutAt[p]; ok {
		return &cutReader{strings.NewReader(c), n, errors.New("sector unreadable")}, nil
	}
	if n, ok := f.shortAt[p]; ok {
		return &cutReader{strings.NewReader(c), n, io.EOF}, nil
	}
	return strings.NewReader(c), nil
}

// zipEntries reads an archive: its names in order, and their contents.
func zipEntries(t *testing.T, b []byte) ([]string, map[string]string) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	out := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		c, _ := io.ReadAll(rc)
		rc.Close()
		names = append(names, f.Name)
		out[f.Name] = string(c)
	}
	return names, out
}

func testVolume() *fakeVolume {
	return &fakeVolume{
		files: map[string]string{
			`\Users\ana\Desktop\bilant.xlsx`: "bilant",
			`\Users\ana\Desktop\factura.pdf`: "factura",
			`\Users\ana\Documents\saga.zip`:  "saga-archive",
			`\Users\ana\Documents\lost.dat`:  "x",
			`\Users\ana\Documents\cut.bin`:   "0123456789",
			`\Users\ana\Documents\short.bin`: "abcdefghij",
			`\Windows\win.ini`:               "ini",
			`\Kits\a.txt`:                    "a",
		},
		dirs: map[string]bool{
			`\Users`: true, `\Users\ana`: true, `\Users\ana\Desktop`: true, `\Users\ana\Documents`: true,
			`\Users\ana\Gol`: true, `\Users\ana\Stricat`: true, `\Windows`: true, `\Kits`: true,
		},
		broken:  map[string]bool{`\Users\ana\Documents\lost.dat`: true},
		cutAt:   map[string]int{`\Users\ana\Documents\cut.bin`: 4},
		shortAt: map[string]int{`\Users\ana\Documents\short.bin`: 3},
		badList: map[string]bool{`\Users\ana\Stricat`: true},
		extra: map[string][]imaging.Entry{
			// What a damaged or hostile file system could list, and an alternate data stream.
			`\Users\ana\Desktop`: {
				{Name: "..", Path: `\Users\ana\Desktop\..`, Size: 1},
				{Name: "a/../../evil.txt", Path: `\Users\ana\Desktop\a/../../evil.txt`, Size: 1},
				{Name: "factura.pdf:Zone.Identifier", Path: `\Users\ana\Desktop\factura.pdf:Zone.Identifier`, Size: 26},
			},
		},
	}
}

func TestStreamVolumeFiles(t *testing.T) {
	ctx := context.Background()
	v := testVolume()

	// One file comes as it is, with its name and size.
	w := httptest.NewRecorder()
	started, err := streamVolumeFiles(ctx, w, v, []string{`/Users/ana/Desktop/bilant.xlsx`}, "image8.zip", "NECITITE.txt")
	if !started || err != nil || w.Body.String() != "bilant" || w.Header().Get("Content-Length") != "6" ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "bilant.xlsx") {
		t.Fatalf("one file: %v %v %q %v", started, err, w.Body.String(), w.Header())
	}
	// One file that ends short of its size: the connection is cut, not a short file handed over as whole.
	w = httptest.NewRecorder()
	if started, err := streamVolumeFiles(ctx, w, v, []string{`\Users\ana\Documents\short.bin`}, "image8.zip", "NECITITE.txt"); !started || err == nil {
		t.Fatalf("short file: %v %v", started, err)
	}

	// Two files of one folder, spelled in another case: a ZIP with just their names. Each file is
	// read without listing its folder again.
	w = httptest.NewRecorder()
	v.listings = 0
	if started, err := streamVolumeFiles(ctx, w, v, []string{`\Users\ana\Desktop\bilant.xlsx`, `\users\ana\desktop\factura.pdf`}, "image8.zip", "NECITITE.txt"); !started || err != nil {
		t.Fatalf("two files: %v %v", started, err)
	}
	if names, got := zipEntries(t, w.Body.Bytes()); strings.Join(names, ",") != "bilant.xlsx,factura.pdf" || got["factura.pdf"] != "factura" {
		t.Fatalf("two files: %v", got)
	}
	if v.listings > 2 {
		t.Errorf("two files listed their folder %d times", v.listings)
	}

	// A folder: under its own name, empty folders kept, what cannot be read listed last; hostile names
	// and alternate data streams never become entries.
	w = httptest.NewRecorder()
	if started, err := streamVolumeFiles(ctx, w, v, []string{`\Users\ana`}, "image8.zip", "NECITITE.txt"); !started || err != nil {
		t.Fatalf("folder: %v %v", started, err)
	}
	names, got := zipEntries(t, w.Body.Bytes())
	if got["ana/Desktop/bilant.xlsx"] != "bilant" || got["ana/Documents/saga.zip"] != "saga-archive" || got["ana/Documents/cut.bin"] != "0123" {
		t.Fatalf("folder: %v", got)
	}
	if _, ok := got["ana/Gol/"]; !ok {
		t.Fatalf("empty folder missing: %v", names)
	}
	for _, n := range names {
		if strings.Contains(n, "..") || strings.Contains(n, ":") || strings.HasPrefix(n, "/") || n == "ana/Documents/lost.dat" {
			t.Errorf("entry %q in the archive", n)
		}
		if !strings.HasPrefix(n, "ana/") && n != "NECITITE.txt" {
			t.Errorf("entry %q outside the folder", n)
		}
	}
	errs := got["NECITITE.txt"]
	for _, want := range []string{
		`\Users\ana\Documents\lost.dat: stream missing`,
		`\Users\ana\Documents\cut.bin: incomplete in the archive: sector unreadable`,
		`\Users\ana\Documents\short.bin: incomplete in the archive: 3 of 10 bytes read`,
		`\Users\ana\Stricat: index damaged`,
		`\Users\ana\Desktop\..: name not allowed in an archive`,
		`\Users\ana\Desktop\a/../../evil.txt: name not allowed in an archive`,
	} {
		if !strings.Contains(errs, want) {
			t.Errorf("list of unreadable files lacks %q:\n%s", want, errs)
		}
	}
	if strings.Contains(errs, "Zone.Identifier") {
		t.Errorf("an alternate data stream was reported:\n%s", errs)
	}

	// Paths of different folders keep the folders under the one they share; the whole disk keeps all.
	w = httptest.NewRecorder()
	if _, err := streamVolumeFiles(ctx, w, v, []string{`\Users\ana\Desktop\factura.pdf`, `\Windows\win.ini`}, "image8.zip", "NECITITE.txt"); err != nil {
		t.Fatal(err)
	}
	if names, got := zipEntries(t, w.Body.Bytes()); len(names) != 2 || got["Users/ana/Desktop/factura.pdf"] != "factura" || got["Windows/win.ini"] != "ini" {
		t.Fatalf("two folders: %v", names)
	}
	w = httptest.NewRecorder()
	if _, err := streamVolumeFiles(ctx, w, v, []string{`/`}, "image8.zip", "NECITITE.txt"); err != nil {
		t.Fatal(err)
	}
	if _, got := zipEntries(t, w.Body.Bytes()); got["Windows/win.ini"] != "ini" || got["Users/ana/Desktop/bilant.xlsx"] != "bilant" {
		t.Fatalf("whole disk: %v", got)
	}

	// A file already called like the list of errors: the list takes another name.
	w = httptest.NewRecorder()
	v.files[`\Users\ana\Documents\necitite.TXT`] = "mine"
	if _, err := streamVolumeFiles(ctx, w, v, []string{`\Users\ana\Documents`}, "image8.zip", "NECITITE.txt"); err != nil {
		t.Fatal(err)
	}
	names, got = zipEntries(t, w.Body.Bytes())
	if got["Documents/necitite.TXT"] != "mine" || !strings.Contains(got["NECITITE.txt"], "lost.dat") {
		t.Fatalf("errors list beside a file of the same name: %v", names)
	}
	delete(v.files, `\Users\ana\Documents\necitite.TXT`)
	// At the top of the archive, the same name in another case is taken too.
	v.files[`\Users\ana\Gol\necitite.txt`] = "top"
	v.files[`\Users\ana\Gol\rupt.dat`] = "x"
	v.broken[`\Users\ana\Gol\rupt.dat`] = true
	w = httptest.NewRecorder()
	if _, err := streamVolumeFiles(ctx, w, v, []string{`\Users\ana\Gol\necitite.txt`, `\Users\ana\Gol\rupt.dat`}, "image8.zip", "NECITITE.txt"); err != nil {
		t.Fatal(err)
	}
	names, got = zipEntries(t, w.Body.Bytes())
	if strings.Join(names, ",") != "necitite.txt,_NECITITE.txt" || got["necitite.txt"] != "top" || !strings.Contains(got["_NECITITE.txt"], "rupt.dat") {
		t.Fatalf("errors list beside a file of the same name at the top: %v", names)
	}
	delete(v.files, `\Users\ana\Gol\necitite.txt`)
	delete(v.files, `\Users\ana\Gol\rupt.dat`)

	// A chosen folder called like the list of errors: the list takes another name.
	v.dirs[`\Users\ana\Gol\NECITITE.txt`] = true
	v.files[`\Users\ana\Gol\NECITITE.txt\rupt.dat`] = "x"
	v.broken[`\Users\ana\Gol\NECITITE.txt\rupt.dat`] = true
	w = httptest.NewRecorder()
	if _, err := streamVolumeFiles(ctx, w, v, []string{`\Users\ana\Gol\NECITITE.txt`}, "image8.zip", "NECITITE.txt"); err != nil {
		t.Fatal(err)
	}
	names, got = zipEntries(t, w.Body.Bytes())
	if strings.Join(names, ",") != "_NECITITE.txt" || !strings.Contains(got["_NECITITE.txt"], "rupt.dat") {
		t.Fatalf("errors list beside a folder of the same name: %v", names)
	}
	delete(v.dirs, `\Users\ana\Gol\NECITITE.txt`)
	delete(v.files, `\Users\ana\Gol\NECITITE.txt\rupt.dat`)

	// A folder and something inside it, the same file twice, or the whole disk with anything: each once.
	for _, sel := range [][]string{
		{`\Users\ana\Desktop`, `\Users\ana\Desktop\bilant.xlsx`, `\users\ANA\desktop\factura.pdf`},
		{`\Users\ana\Desktop\bilant.xlsx`, `\Users\ana\Desktop`},
	} {
		w = httptest.NewRecorder()
		if _, err := streamVolumeFiles(ctx, w, v, sel, "image8.zip", "NECITITE.txt"); err != nil {
			t.Fatal(err)
		}
		names, _ = zipEntries(t, w.Body.Bytes())
		if strings.Join(names, ",") != "Desktop/bilant.xlsx,Desktop/factura.pdf,NECITITE.txt" {
			t.Fatalf("%v: %v", sel, names)
		}
	}
	w = httptest.NewRecorder()
	if _, err := streamVolumeFiles(ctx, w, v, []string{`\Windows\win.ini`, `\Windows\WIN.INI`}, "image8.zip", "NECITITE.txt"); err != nil || w.Body.String() != "ini" {
		t.Fatalf("same file twice: %v %q", err, w.Body.String())
	}
	w = httptest.NewRecorder()
	if _, err := streamVolumeFiles(ctx, w, v, []string{`\Windows\win.ini`, `/`}, "image8.zip", "NECITITE.txt"); err != nil {
		t.Fatal(err)
	}
	names, _ = zipEntries(t, w.Body.Bytes())
	count := 0
	for _, n := range names {
		if n == "Windows/win.ini" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("whole disk and a file of it: %v", names)
	}

	// A data stream anywhere in a chosen path: refused before anything is read.
	for _, bad := range []string{`\Windows:ads\win.ini`, `\Windows\win.ini:Zone.Identifier`} {
		w = httptest.NewRecorder()
		if started, err := streamVolumeFiles(ctx, w, v, []string{bad}, "image8.zip", "NECITITE.txt"); started || err == nil {
			t.Fatalf("%s: %v %v", bad, started, err)
		}
	}

	// A path that is not there: refused before anything is sent.
	w = httptest.NewRecorder()
	if started, err := streamVolumeFiles(ctx, w, v, []string{`\Users\ana`, `\Users\ion`}, "image8.zip", "NECITITE.txt"); started || err == nil || w.Body.Len() != 0 {
		t.Fatalf("missing path: %v %v", started, err)
	}

	// A client that goes away stops the archive; it is not listed as unreadable.
	fw := &failingWriter{ResponseRecorder: httptest.NewRecorder(), left: 30}
	if started, err := streamVolumeFiles(ctx, fw, v, []string{`\Users`}, "image8.zip", "NECITITE.txt"); !started || err == nil {
		t.Fatalf("client gone: %v %v", started, err)
	}
	// A request that ends stops the copy between two reads.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	w = httptest.NewRecorder()
	if started, err := streamVolumeFiles(cancelled, w, v, []string{`\Users\ana\Desktop\bilant.xlsx`}, "image8.zip", "NECITITE.txt"); !started || !errors.Is(err, context.Canceled) || w.Body.Len() != 0 {
		t.Fatalf("cancelled one file: %v %v %q", started, err, w.Body.String())
	}
	w = httptest.NewRecorder()
	if _, err := streamVolumeFiles(cancelled, w, v, []string{`\Users`}, "image8.zip", "NECITITE.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled folder: %v", err)
	}
}

type failingWriter struct {
	*httptest.ResponseRecorder
	left int
}

func (f *failingWriter) Write(b []byte) (int, error) {
	if f.left <= 0 {
		return 0, errors.New("connection reset")
	}
	if len(b) > f.left {
		b = b[:f.left]
	}
	f.left -= len(b)
	f.ResponseRecorder.Write(b)
	return len(b), errors.New("connection reset")
}

func TestCommonFolder(t *testing.T) {
	for _, c := range []struct {
		sel  []string
		want int
	}{
		{[]string{`\Users\ana`}, 1},
		{[]string{`\a.txt`}, 0},
		{[]string{`\`}, 0},
		{[]string{`\Users\ana\a`, `\Users\ana\b`}, 2},
		{[]string{`\Users\ana\a`, `\USERS\ANA\b`}, 2},
		{[]string{`\K\a.txt`, `\k\b.txt`}, 1},
		{[]string{`\Users\ana\a`, `\Users\anabela\b`}, 1},
		{[]string{`\Users\ana\a`, `\Windows\x`}, 0},
		{[]string{`\Users\ana\a`, `\Users`}, 0},
	} {
		if got := commonFolder(c.sel); got != c.want {
			t.Errorf("commonFolder(%v) = %d, want %d", c.sel, got, c.want)
		}
	}
}

func TestZipMethod(t *testing.T) {
	for name, want := range map[string]uint16{
		"saga.ZIP": zip.Store, "poza.jpg": zip.Store, "bilant.xlsx": zip.Store, "factura.pdf": zip.Store,
		"date.dbf": zip.Deflate, "notă.txt": zip.Deflate, "fara-extensie": zip.Deflate, "outlook.pst": zip.Deflate,
	} {
		if got := zipMethod(name); got != want {
			t.Errorf("zipMethod(%q) = %d, want %d", name, got, want)
		}
	}
}

func TestErrorsFileName(t *testing.T) {
	for _, bad := range []string{"..", "a/b.txt", `a\b.txt`, "x:y", "a*.txt", strings.Repeat("a", 101)} {
		if _, err := errorsFileName(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if n, err := errorsFileName(""); err != nil || n != "UNREADABLE-FILES.txt" {
		t.Errorf("default: %q %v", n, err)
	}
	if n, err := errorsFileName("FISIERE-NECITITE.txt"); err != nil || n != "FISIERE-NECITITE.txt" {
		t.Errorf("own name: %q %v", n, err)
	}
}
