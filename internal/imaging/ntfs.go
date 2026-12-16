package imaging

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/max-zit/backupzit/internal/repo"
	ntfs "www.velocidex.com/golang/go-ntfs/parser"
)

// PartitionReader exposes a partition image as an io.ReaderAt. Blocks are
// loaded from the repository on demand and cached; unused blocks read as
// zeros.
type PartitionReader struct {
	ctx  context.Context
	r    *repo.Repository
	p    *repo.PartitionImage
	ids  []repo.ID
	size int64

	mu    sync.Mutex
	cache map[uint64]*list.Element
	lru   *list.List
	max   int

	// Read-ahead (Unirea fork, December 2026): blocks are loaded from
	// storage one request each, so a file read block after block waited for
	// every request in turn (about 1 MB/s from S3). While reads go forward,
	// the next ahead blocks load at the same time.
	ahead   int
	loading map[uint64]*pendingBlock
	ahead0  int            // read-ahead loads running now
	last    uint64         // the block read last, to tell a forward read from a jump
	read    bool           // a block was read before (last is meaningful)
	closed  bool           // no more read-ahead
	running sync.WaitGroup // loads still running, waited for by Close
}

// aheadSlots bounds the read-ahead loads of all readers together, so many
// open volumes cannot pile up requests and memory.
var aheadSlots = make(chan struct{}, 64)

type cachedBlock struct {
	idx  uint64
	data []byte
}

// pendingBlock is a block being loaded; done closes when data or err is set.
type pendingBlock struct {
	done chan struct{}
	data []byte
	err  error
}

// SetReadAhead makes forward reads load up to n of the next blocks in
// parallel (0: none, the default). The cache keeps at least room for them.
func (pr *PartitionReader) SetReadAhead(n int) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	pr.ahead = max(n, 0)
	pr.max = max(pr.max, 4*pr.ahead)
}

// NewPartitionReader opens the block map of an included partition.
func NewPartitionReader(ctx context.Context, r *repo.Repository, p *repo.PartitionImage) (*PartitionReader, error) {
	if !p.Included {
		return nil, fmt.Errorf("partition %d was not included in the backup", p.Number)
	}
	ids, err := r.LoadBlockMap(ctx, p)
	if err != nil {
		return nil, err
	}
	return &PartitionReader{ctx: ctx, r: r, p: p, ids: ids, size: int64(p.Length), // #nosec G115 -- disk offsets, sizes and partition numbers are within range
		cache: map[uint64]*list.Element{}, lru: list.New(), max: 64, loading: map[uint64]*pendingBlock{}}, nil
}

// Size is the partition length in bytes.
func (pr *PartitionReader) Size() int64 { return pr.size }

// Close stops the read-ahead and waits for the loads still running, so the
// repository can be closed after it.
func (pr *PartitionReader) Close() {
	pr.mu.Lock()
	pr.closed = true
	pr.mu.Unlock()
	pr.running.Wait()
}

func (pr *PartitionReader) block(idx uint64) ([]byte, error) {
	pr.mu.Lock()
	forward := pr.read && idx == pr.last+1
	pr.last, pr.read = idx, true
	if e, ok := pr.cache[idx]; ok {
		pr.lru.MoveToFront(e)
		data := e.Value.(*cachedBlock).data
		if forward {
			pr.readAhead(idx)
		}
		pr.mu.Unlock()
		return data, nil
	}
	p := pr.fetch(idx, false)
	if forward {
		pr.readAhead(idx)
	}
	pr.mu.Unlock()
	<-p.done
	if p.err != nil {
		return nil, fmt.Errorf("block %d: %w", idx, p.err)
	}
	return p.data, nil
}

// fetch starts loading block idx, or joins the load already running. A
// read-ahead load (ahead) starts only while this reader has fewer than
// pr.ahead of them running and a shared slot is free; otherwise it returns
// nil. The caller holds pr.mu.
func (pr *PartitionReader) fetch(idx uint64, ahead bool) *pendingBlock {
	if p, ok := pr.loading[idx]; ok {
		return p
	}
	if ahead {
		if pr.closed || pr.ahead0 >= pr.ahead {
			return nil
		}
		select {
		case aheadSlots <- struct{}{}:
		default:
			return nil
		}
		pr.ahead0++
	}
	p := &pendingBlock{done: make(chan struct{})}
	pr.loading[idx] = p
	pr.running.Add(1)
	go func() {
		defer pr.running.Done()
		id := pr.ids[idx]
		if !id.IsNull() {
			p.data, p.err = pr.r.LoadBlob(pr.ctx, repo.DataBlob, id)
		}
		pr.mu.Lock()
		if ahead {
			pr.ahead0--
			<-aheadSlots
		}
		delete(pr.loading, idx)
		if p.err == nil {
			if _, ok := pr.cache[idx]; !ok {
				pr.cache[idx] = pr.lru.PushFront(&cachedBlock{idx: idx, data: p.data})
			}
			for pr.lru.Len() > pr.max {
				old := pr.lru.Back()
				pr.lru.Remove(old)
				delete(pr.cache, old.Value.(*cachedBlock).idx)
			}
		}
		pr.mu.Unlock()
		close(p.done)
	}()
	return p
}

// aheadOn tells whether read-ahead is on; aheadWindow is its window in blocks.
func (pr *PartitionReader) aheadOn() bool {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	return pr.ahead > 0 && !pr.closed
}

func (pr *PartitionReader) aheadWindow() int {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	return pr.ahead
}

// warm starts loading block idx ahead of need, unless it is cached, loading
// or unused. It reports false when there is no room for another load now.
func (pr *PartitionReader) warm(idx uint64) bool {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if idx >= uint64(len(pr.ids)) || pr.ids[idx].IsNull() {
		return true
	}
	if _, ok := pr.cache[idx]; ok {
		return true
	}
	if _, ok := pr.loading[idx]; ok {
		return true
	}
	return pr.fetch(idx, true) != nil
}

// readAhead starts loading the blocks after idx that are neither cached nor
// loading, up to pr.ahead of them. A failed one is simply read again when
// it is needed. The caller holds pr.mu.
func (pr *PartitionReader) readAhead(idx uint64) {
	for k := uint64(1); k <= uint64(pr.ahead); k++ { // #nosec G115 -- small, non-negative
		j := idx + k
		if j >= uint64(len(pr.ids)) {
			return
		}
		if _, ok := pr.cache[j]; ok {
			continue
		}
		if pr.ids[j].IsNull() {
			continue
		}
		if _, ok := pr.loading[j]; ok {
			continue
		}
		if pr.fetch(j, true) == nil {
			return // no room for more now
		}
	}
}

// ReadAt implements io.ReaderAt.
func (pr *PartitionReader) ReadAt(b []byte, off int64) (int, error) {
	if off >= pr.size {
		return 0, io.EOF
	}
	bs := int64(pr.p.BlockSize)
	n := 0
	for n < len(b) && off < pr.size {
		idx := uint64(off / bs) // #nosec G115 -- disk offsets, sizes and partition numbers are within range
		inner := off % bs
		data, err := pr.block(idx)
		if err != nil {
			return n, err
		}
		want := min(int64(len(b)-n), bs-inner, pr.size-off)
		if data == nil { // unused block
			clear(b[n : n+int(want)])
		} else {
			avail := int64(len(data)) - inner
			if avail < want {
				clear(b[n+int(max(avail, 0)) : n+int(want)])
				want2 := max(avail, 0)
				copy(b[n:], data[inner:inner+want2])
			} else {
				copy(b[n:], data[inner:inner+want])
			}
		}
		n += int(want)
		off += want
	}
	if n < len(b) {
		return n, io.EOF
	}
	return n, nil
}

// Volume is a read-only NTFS file system inside a partition image.
type Volume struct {
	ctx *ntfs.NTFSContext
	mu  sync.Mutex       // go-ntfs contexts are not safe for concurrent use
	pr  *PartitionReader // the image under it, when opened from a repository
}

// SetReadAhead makes forward reads of the volume load up to n blocks ahead
// from the repository (see PartitionReader.SetReadAhead). Whoever turns it
// on calls Close before closing the repository.
func (v *Volume) SetReadAhead(n int) {
	if v.pr != nil {
		v.pr.SetReadAhead(n)
	}
}

// Close stops the volume's read-ahead and waits for its loads.
func (v *Volume) Close() {
	if v.pr != nil {
		v.pr.Close()
	}
}

// Entry is a directory entry inside an image.
type Entry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"` // `\Users\ana`
	IsDir   bool      `json:"is_dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mtime"`
	// MFT is the file's record in the master file table, from the listing; ReadEntry opens it
	// directly instead of walking the path again (0: unknown).
	MFT int64 `json:"-"`
}

// ErrNotNTFS is returned for partitions without an NTFS file system.
var ErrNotNTFS = errors.New("partition does not contain an NTFS file system")

// OpenVolume opens the NTFS file system of an included partition.
func OpenVolume(ctx context.Context, r *repo.Repository, p *repo.PartitionImage) (*Volume, error) {
	if !strings.EqualFold(p.FileSystem, "NTFS") {
		return nil, ErrNotNTFS
	}
	pr, err := NewPartitionReader(ctx, r, p)
	if err != nil {
		return nil, err
	}
	v, err := OpenNTFS(pr)
	if err != nil {
		return nil, err
	}
	v.pr = pr
	return v, nil
}

// OpenNTFS opens an NTFS file system on any reader (e.g. a partition inside
// a virtual machine disk).
func OpenNTFS(pr io.ReaderAt) (*Volume, error) {
	// 16 pages of 1 MiB (Unirea fork, December 2026; it was 128): the
	// partition reader below already keeps the blocks it loaded, so a large
	// page cache here mostly held the same data twice, per open volume.
	paged, err := ntfs.NewPagedReader(pr, 1024*1024, 16)
	if err != nil {
		return nil, err
	}
	c, err := ntfs.GetNTFSContext(paged, 0)
	if err != nil {
		return nil, fmt.Errorf("read NTFS: %w", err)
	}
	return &Volume{ctx: c}, nil
}

// CleanPath normalises a path inside the volume to `\a\b` form.
func CleanPath(p string) string {
	p = strings.ReplaceAll(p, "/", `\`)
	var parts []string
	for _, s := range strings.Split(p, `\`) {
		switch s {
		case "", ".":
		case "..":
			if len(parts) > 0 {
				parts = parts[:len(parts)-1]
			}
		default:
			parts = append(parts, s)
		}
	}
	return `\` + strings.Join(parts, `\`)
}

func (v *Volume) open(p string) (*ntfs.MFT_ENTRY, error) {
	root, err := v.ctx.GetMFT(5)
	if err != nil {
		return nil, err
	}
	p = CleanPath(p)
	if p == `\` {
		return root, nil
	}
	return root.Open(v.ctx, strings.TrimPrefix(p, `\`))
}

// List returns the entries of a directory, folders first. NTFS metadata
// files ($MFT, ...) are hidden.
func (v *Volume) List(dir string) ([]Entry, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	dir = CleanPath(dir)
	e, err := v.open(dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	seen := map[string]bool{}
	var out []Entry
	for _, fi := range ntfs.ListDir(v.ctx, e) {
		if fi == nil || fi.IsSlack || fi.Name == "" || fi.Name == "." || fi.NameType == "DOS" {
			continue
		}
		if strings.HasPrefix(fi.Name, "$") && dir == `\` {
			continue
		}
		key := strings.ToLower(fi.Name)
		if seen[key] {
			continue
		}
		seen[key] = true
		p := dir + `\` + fi.Name
		if dir == `\` {
			p = `\` + fi.Name
		}
		e := Entry{Name: fi.Name, Path: p, IsDir: fi.IsDir, Size: fi.Size, ModTime: fi.Mtime}
		if id, _, _, _, err := ntfs.ParseMFTId(fi.MFTId); err == nil && id > 0 {
			e.MFT = id
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// Stat returns the entry for a path.
func (v *Volume) Stat(p string) (Entry, error) {
	p = CleanPath(p)
	if p == `\` {
		return Entry{Name: `\`, Path: `\`, IsDir: true}, nil
	}
	parent := CleanPath(p[:strings.LastIndex(p, `\`)])
	name := p[strings.LastIndex(p, `\`)+1:]
	entries, err := v.List(parent)
	if err != nil {
		return Entry{}, err
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name, name) {
			return e, nil
		}
	}
	return Entry{}, fmt.Errorf("%s: not found", p)
}

// ExtractStats summarises an extraction.
type ExtractStats struct {
	Files    uint64
	Dirs     uint64
	Bytes    uint64
	Duration time.Duration
	Errors   []string
}

// Extract copies paths (files or folders, recursively) out of the volume.
// Each path is written to dest(path), e.g. `D:\Restore\Users\ana\x.txt`.
func (v *Volume) Extract(ctx context.Context, paths []string, dest func(p string) string, progress func(*ExtractStats)) (*ExtractStats, error) {
	st := &ExtractStats{}
	start := time.Now()
	var walk func(e Entry) error
	walk = func(e Entry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		target := dest(e.Path)
		if e.IsDir {
			if err := os.MkdirAll(target, 0o755); err != nil { // #nosec G301 -- folder of restored or copied files, like the original
				st.Errors = append(st.Errors, fmt.Sprintf("%s: %v", e.Path, err))
				return nil
			}
			children, err := v.List(e.Path)
			if err != nil {
				st.Errors = append(st.Errors, fmt.Sprintf("%s: %v", e.Path, err))
				return nil
			}
			for _, c := range children {
				if err := walk(c); err != nil {
					return err
				}
			}
			st.Dirs++
			if !e.ModTime.IsZero() {
				_ = os.Chtimes(target, e.ModTime, e.ModTime)
			}
			return nil
		}
		n, err := v.extractFile(e, target)
		if err != nil {
			st.Errors = append(st.Errors, fmt.Sprintf("%s: %v", e.Path, err))
			return nil
		}
		st.Files++
		st.Bytes += uint64(n) // #nosec G115 -- disk offsets, sizes and partition numbers are within range
		if progress != nil {
			progress(st)
		}
		return nil
	}
	for _, p := range paths {
		e, err := v.Stat(p)
		if err != nil {
			st.Errors = append(st.Errors, err.Error())
			continue
		}
		if err := walk(e); err != nil {
			return st, err
		}
	}
	st.Duration = time.Since(start)
	return st, nil
}

func (v *Volume) extractFile(e Entry, target string) (int64, error) {
	v.mu.Lock()
	mft, err := v.open(e.Path)
	var data ntfs.RangeReaderAt
	if err == nil {
		data, err = ntfs.OpenStream(v.ctx, mft, ntfs.ATTR_TYPE_DATA, ntfs.WILDCARD_STREAM_ID, ntfs.WILDCARD_STREAM_NAME)
	}
	v.mu.Unlock()
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil { // #nosec G301 -- folder of restored or copied files, like the original
		return 0, err
	}
	tmp := target + ".bzpart"
	// NTFS has no Unix permissions: only the owner may read restored
	// files on Linux (on Windows the target folder's ACL applies).
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304 -- file in the restore target chosen by the administrator
	if err != nil {
		return 0, err
	}
	buf := make([]byte, 1<<20)
	var off int64
	for off < e.Size {
		want := min(int64(len(buf)), e.Size-off)
		v.mu.Lock()
		n, rerr := data.ReadAt(buf[:want], off)
		v.mu.Unlock()
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				_ = f.Close()
				_ = os.Remove(tmp)
				return 0, err
			}
			off += int64(n)
		}
		if rerr != nil && rerr != io.EOF {
			_ = f.Close()
			_ = os.Remove(tmp)
			return 0, rerr
		}
		if n == 0 {
			break
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	if off != e.Size {
		_ = os.Remove(tmp)
		return 0, fmt.Errorf("read %d of %d bytes", off, e.Size)
	}
	_ = os.Remove(target)
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	if !e.ModTime.IsZero() {
		_ = os.Chtimes(target, e.ModTime, e.ModTime)
	}
	return off, nil
}

// OpenSnapshotVolume opens the NTFS volume of a partition of sn; ref is a
// PartRef (the partition number for the first disk image).
func OpenSnapshotVolume(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, ref int) (*repo.PartitionImage, *Volume, error) {
	img, part := SplitPartRef(ref)
	if len(sn.Images) == 0 {
		return nil, nil, fmt.Errorf("snapshot %s is not an image backup", sn.ID.Short())
	}
	if img < 0 || img >= len(sn.Images) {
		return nil, nil, fmt.Errorf("image has no disk %d", img)
	}
	for i := range sn.Images[img].Partitions {
		p := &sn.Images[img].Partitions[i]
		if p.Number == part {
			if p.FileSystem == "" && p.Included && IsLDMDataImage(p) {
				// A dynamic disk's data partition (Unirea fork, 16 December
				// 2026): opened when its volume, one plex of a mirror, starts
				// where the partition starts; anything else is not an NTFS
				// boot sector there and fails to open.
				q := *p
				q.FileSystem = "NTFS"
				v, err := OpenVolume(ctx, r, &q)
				if err != nil {
					return p, nil, fmt.Errorf("dynamic disk partition %d: %w", part, err)
				}
				return &q, v, nil
			}
			v, err := OpenVolume(ctx, r, p)
			return p, v, err
		}
	}
	return nil, nil, fmt.Errorf("image has no partition %d", part)
}

// DestFunc maps paths inside a partition to restore targets: below target,
// or to the partition's original drive when target is empty. Below a target
// the drive letter becomes the first folder (D:\Restore\C\Users\...), as
// with file backups; a partition without a drive letter keeps its paths.
func DestFunc(p *repo.PartitionImage, target string) (func(string) string, error) {
	if target == "" {
		if len(p.MountPoints) == 0 {
			return nil, fmt.Errorf("partition %d had no drive letter; choose a folder to restore into", p.Number)
		}
		root := p.MountPoints[0]
		return func(path string) string {
			return filepath.Join(root, filepath.FromSlash(strings.ReplaceAll(path, `\`, "/")))
		}, nil
	}
	base := target
	if len(p.MountPoints) > 0 {
		if m := p.MountPoints[0]; len(m) >= 2 && m[1] == ':' && unicode.IsLetter(rune(m[0])) {
			base = filepath.Join(target, strings.ToUpper(m[:1]))
		}
	}
	return func(path string) string {
		return filepath.Join(base, filepath.FromSlash(strings.ReplaceAll(path, `\`, "/")))
	}, nil
}

// ReadFile returns a reader for the contents of a file.
func (v *Volume) ReadFile(p string) (io.Reader, int64, error) {
	e, err := v.Stat(p)
	if err != nil {
		return nil, 0, err
	}
	r, err := v.ReadEntry(e)
	return r, e.Size, err
}

// ReadEntry returns a reader for the contents of a file already listed, without listing its folder
// again (Unirea fork: a folder downloaded as ZIP reads each of its files).
func (v *Volume) ReadEntry(e Entry) (io.Reader, error) {
	if e.IsDir {
		return nil, fmt.Errorf("%s is a folder", e.Path)
	}
	v.mu.Lock()
	var mft *ntfs.MFT_ENTRY
	var err error
	if e.MFT > 0 {
		// Straight to the record: walking the path searches every folder index on the way, once
		// per file of a downloaded folder.
		mft, err = v.ctx.GetMFT(e.MFT)
	} else {
		mft, err = v.open(e.Path)
	}
	var data ntfs.RangeReaderAt
	var runs []diskRun
	if err == nil {
		data, err = ntfs.OpenStream(v.ctx, mft, ntfs.ATTR_TYPE_DATA, ntfs.WILDCARD_STREAM_ID, ntfs.WILDCARD_STREAM_NAME)
	}
	if err == nil && v.pr != nil && v.pr.aheadOn() {
		runs = fileRuns(v.ctx, mft)
	}
	v.mu.Unlock()
	if err != nil {
		return nil, err
	}
	sr := io.NewSectionReader(lockedReaderAt{v, data}, 0, e.Size)
	if len(runs) == 0 {
		return sr, nil
	}
	return &aheadFile{sr: sr, pr: v.pr, runs: runs, size: e.Size}, nil
}

// diskRun is a piece of a file on the partition: file bytes [file,
// file+length) are at partition byte disk (-1: a hole, read as zeros).
type diskRun struct{ file, disk, length int64 }

// fileRuns lists where the data of a file lies on the partition, in file
// order, or nil when it is not plain clusters (small files kept inside their
// MFT record, compressed files). The caller holds the volume lock.
func fileRuns(ctx *ntfs.NTFSContext, mft *ntfs.MFT_ENTRY) []diskRun {
	vcns := ntfs.GetAllVCNs(ctx, mft, ntfs.ATTR_TYPE_DATA, ntfs.WILDCARD_STREAM_ID, ntfs.WILDCARD_STREAM_NAME)
	if len(vcns) == 0 || vcns[0].IsResident() || ntfs.IsCompressed(vcns[0].Flags()) || ctx.ClusterSize <= 0 {
		return nil
	}
	sort.Slice(vcns, func(i, j int) bool { return vcns[i].Runlist_vcn_start() < vcns[j].Runlist_vcn_start() })
	sparse := ntfs.IsSparse(vcns[0].Flags())
	var out []diskRun
	var file int64
	for _, vcn := range vcns {
		for _, r := range vcn.RunList() {
			if r.Length <= 0 {
				continue
			}
			d := diskRun{file: file, disk: r.Offset * ctx.ClusterSize, length: r.Length * ctx.ClusterSize}
			if sparse && r.RelativeUrnOffset == 0 {
				d.disk = -1
			}
			out = append(out, d)
			file += d.length
		}
	}
	// Past the initialized size the file reads as zeros (OpenStream gives them): nothing to load.
	if init := int64(vcns[0].Initialized_size()); init >= 0 { // #nosec G115 -- sizes of a volume
		var cut []diskRun
		for _, d := range out {
			switch {
			case d.disk < 0 || d.file+d.length <= init:
				cut = append(cut, d)
			case d.file >= init:
				cut = append(cut, diskRun{file: d.file, disk: -1, length: d.length})
			default:
				head := init - d.file
				cut = append(cut, diskRun{file: d.file, disk: d.disk, length: head},
					diskRun{file: init, disk: -1, length: d.length - head})
			}
		}
		out = cut
	}
	return out
}

// aheadFile reads a file forward and, before each read, has its next blocks
// loading: by the file's own pieces, so a file scattered over the disk (a
// large archive on a full disk) is read ahead as well as one in a single
// piece (Unirea fork, December 2026).
type aheadFile struct {
	sr   *io.SectionReader
	pr   *PartitionReader
	runs []diskRun
	size int64
	pos  int64
}

func (f *aheadFile) Read(b []byte) (int, error) {
	f.warm()
	n, err := f.sr.ReadAt(b, f.pos)
	f.pos += int64(n)
	if err == io.EOF && n > 0 {
		err = nil // the next read says EOF
	}
	return n, err
}

// warm has the next blocks of the file, from pos on, cached or loading. It
// stops early when there is no room for more loads; the next read tries again.
func (f *aheadFile) warm() { f.next(f.pr.warm) }

// next visits, in file order, the different blocks holding the file from pos
// on, at most the reader's window of them (counted whether already cached or
// not, so a file in many small pieces never loads more than will be read
// soon), until visit says stop.
func (f *aheadFile) next(visit func(block uint64) bool) {
	bs := int64(f.pr.p.BlockSize)
	window := f.pr.aheadWindow()
	seen := make([]int64, 0, window) // the different blocks so far (few: a list is enough)
	steps := 0                       // pieces looked at, bounded for files in very many tiny pieces
	i := sort.Search(len(f.runs), func(i int) bool { return f.runs[i].file+f.runs[i].length > f.pos })
	for ; i < len(f.runs) && f.runs[i].file < f.size; i++ {
		r := f.runs[i]
		if r.disk < 0 {
			continue
		}
		lo, hi := max(f.pos, r.file), min(f.size, r.file+r.length)
		for b := (r.disk + lo - r.file) / bs; b <= (r.disk+hi-r.file-1)/bs; b++ {
			if steps++; steps > 64*max(window, 1) {
				return
			}
			if slices.Contains(seen, b) {
				continue
			}
			if len(seen) == window {
				return
			}
			seen = append(seen, b)
			if !visit(uint64(b)) { // #nosec G115 -- partition offsets are non-negative
				return
			}
		}
	}
}

type lockedReaderAt struct {
	v *Volume
	r io.ReaderAt
}

func (l lockedReaderAt) ReadAt(b []byte, off int64) (int, error) {
	l.v.mu.Lock()
	defer l.v.mu.Unlock()
	return l.r.ReadAt(b, off)
}
