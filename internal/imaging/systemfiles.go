package imaging

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	ntfs "www.velocidex.com/golang/go-ntfs/parser"
)

// Files left out of an image by reading the file table of the volume itself
// (Unirea fork, 22 December 2026). Windows refuses to open hiberfil.sys on
// some computers, even for SYSTEM, so its 19 GB went into every copy; and the
// storage of the Windows shadow copies (System Volume Information) changes
// all day and is worthless in a copy: Windows itself lists it among the files
// not to back up (FilesNotToBackup, "VSS Default Provider").

// hiberHead is how much of the start of the hibernation file is stored as
// zeros (its header is in the first page).
const hiberHead = 64 << 10

// shadowSuffix ends the names of the files that hold shadow copies; alone it
// is the name of their catalog.
const shadowSuffix = "{3808876b-c176-4e48-b7ae-04046e6cc752}"

// shadowHead is how much of the start of each shadow copy file is stored as
// zeros, so a restore never finds an older, still valid looking one there.
const shadowHead = 1 << 20

// fileTable reads files' places from the volume's own file table.
type fileTable struct{ ctx *ntfs.NTFSContext }

func openFileTable(rd io.ReaderAt) (t *fileTable, err error) {
	defer noPanic(&err)
	v, err := OpenNTFS(rd)
	if err != nil {
		return nil, err
	}
	return &fileTable{v.ctx}, nil
}

// noPanic turns a panic of the NTFS parser on unexpected data into an error:
// the files then simply stay in the image.
func noPanic(err *error) {
	if p := recover(); p != nil {
		*err = fmt.Errorf("read the file table: %v", p)
	}
}

// free marks the clusters of the system file name, in the root of the
// volume, as free in m; the first head bytes are stored as zeros instead. It
// returns the bytes left out.
func (t *fileTable) free(name string, m *clusterMap, head uint64) (n uint64, err error) {
	defer noPanic(&err)
	root, err := t.ctx.GetMFT(rootRecord)
	if err != nil {
		return 0, err
	}
	f, err := root.Open(t.ctx, name)
	if err != nil {
		return 0, err
	}
	return t.freeEntry(f, rootRecord, name, m, head)
}

// rootRecord is the file table record of a volume's root folder.
const rootRecord = 5

// freeEntry leaves out file f, found as name in the folder of record dir. The
// file's own record must say the same: the entry of a deleted file can stay
// behind in a folder's index, and its record may belong to another file now.
func (t *fileTable) freeEntry(f *ntfs.MFT_ENTRY, dir uint64, name string, m *clusterMap, head uint64) (uint64, error) {
	if !f.Flags().IsSet("ALLOCATED") || f.Flags().IsSet("DIRECTORY") {
		return 0, errors.New("not a file, kept")
	}
	si, err := f.StandardInformation(t.ctx)
	if err != nil {
		return 0, err
	}
	fl := si.Flags()
	if !fl.IsSet("HIDDEN") || !fl.IsSet("SYSTEM") || fl.IsSet("REPARSE_POINT") {
		return 0, errors.New("not the system's own file, kept")
	}
	names := 0
	for _, fn := range f.FileName(t.ctx) {
		if fn.NameType().Name == "DOS" { // the 8.3 name of the same link
			continue
		}
		names++
		if fn.MftReference() != dir || !strings.EqualFold(fn.Name(), name) {
			return 0, errors.New("the folder's entry is out of date, kept")
		}
	}
	if names != 1 {
		return 0, errors.New("the file has several names, kept")
	}
	ext, err := t.extents(f)
	if err != nil {
		return 0, err
	}
	return m.leaveOut(ext, head)
}

// extents lists the clusters of a file, and only when they are all there:
// the pieces of its run list must follow each other and add up to the size
// the file table gives. Anything unexpected is an error, and the file stays.
func (t *fileTable) extents(f *ntfs.MFT_ENTRY) ([]extent, error) {
	var parts []*ntfs.NTFS_ATTRIBUTE
	for _, a := range f.EnumerateAttributes(t.ctx) {
		if a.Type().Value == ntfs.ATTR_TYPE_DATA && a.Name() == "" {
			parts = append(parts, a)
		}
	}
	if len(parts) == 0 {
		return nil, errors.New("no data in the file table, kept")
	}
	if parts[0].IsResident() {
		return nil, nil // kept inside the file table, no clusters
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].Runlist_vcn_start() < parts[j].Runlist_vcn_start() })
	if ntfs.IsCompressedOrSparse(parts[0].Flags()) {
		return nil, errors.New("compressed or sparse, kept")
	}
	var out []extent
	var vcn uint64
	for _, a := range parts {
		if a.IsResident() || a.Runlist_vcn_start() != vcn {
			return nil, errors.New("the file table entry is not complete, kept")
		}
		for _, r := range a.RunList() {
			if r.Length <= 0 || r.Offset <= 0 {
				return nil, errors.New("unexpected run in the file table, kept")
			}
			out = append(out, extent{uint64(r.Offset), uint64(r.Length)}) // #nosec G115 -- checked above
			vcn += uint64(r.Length)                                       // #nosec G115 -- checked above
		}
	}
	if vcn*uint64(t.ctx.ClusterSize) != parts[0].Allocated_size() { // #nosec G115 -- a cluster size
		return nil, errors.New("the file table entry does not add up, kept")
	}
	return out, nil
}

// isNamed reports whether f's own record says it is name in the folder of
// record dir.
func (t *fileTable) isNamed(f *ntfs.MFT_ENTRY, dir uint64, name string) bool {
	for _, fn := range f.FileName(t.ctx) {
		if fn.MftReference() == dir && strings.EqualFold(fn.Name(), name) {
			return true
		}
	}
	return false
}

// freeShadowStorage leaves the storage of the Windows shadow copies out.
func (t *fileTable) freeShadowStorage(m *clusterMap) (total uint64, err error) {
	defer noPanic(&err)
	root, err := t.ctx.GetMFT(rootRecord)
	if err != nil {
		return 0, err
	}
	dir, err := root.Open(t.ctx, "System Volume Information")
	if err != nil {
		return 0, nil // the volume never had any
	}
	if !dir.IsDir(t.ctx) || !t.isNamed(dir, rootRecord, "System Volume Information") {
		return 0, errors.New("System Volume Information: the folder's entry is out of date, kept")
	}
	seen := map[uint64]bool{}
	for _, e := range dir.Dir(t.ctx) {
		name := e.File().Name()
		if !strings.HasSuffix(strings.ToLower(name), shadowSuffix) || seen[e.MftReference()] {
			continue
		}
		seen[e.MftReference()] = true
		f, err := t.ctx.GetMFT(int64(e.MftReference())) // #nosec G115 -- 48 bits
		if err != nil {
			continue
		}
		if n, err := t.freeEntry(f, uint64(dir.Record_number()), name, m, shadowHead); err == nil {
			total += n
		}
	}
	return total, nil
}

// leaveOut marks the extents of a file as free, storing its first head bytes
// as zeros, and returns the bytes left out. Every cluster must be in use now:
// one that is not says the extents and the cluster map do not belong together.
func (m *clusterMap) leaveOut(ext []extent, head uint64) (uint64, error) {
	for _, e := range ext {
		if e.lcn+e.n > m.clusters || e.lcn+e.n < e.lcn {
			return 0, fmt.Errorf("clusters %d+%d outside the volume, kept", e.lcn, e.n)
		}
		for c := e.lcn; c < e.lcn+e.n; c++ {
			if !m.inUse(c) {
				return 0, fmt.Errorf("cluster %d is not in use, kept", c)
			}
		}
	}
	var freed uint64
	left := (head + m.size - 1) / m.size
	for _, e := range ext {
		m.free(e.lcn, e.n)
		freed += e.n * m.size
		if n := min(e.n, left); n > 0 {
			m.blank(e.lcn, n)
			freed -= n * m.size
			left -= n
		}
	}
	return freed, nil
}
