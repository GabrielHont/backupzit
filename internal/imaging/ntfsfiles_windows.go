//go:build windows

package imaging

import (
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

// Unirea fork, 30 November 2026.
const (
	fsctlGetRetrievalPointers    = 0x00090073
	fsctlLookupStreamFromCluster = 0x000901FC
)

// skippedFiles hold nothing a restored Windows needs: it rebuilds the page
// and swap files and starts fresh when the hibernation file is empty (an old
// hibernation image restored with the disk would even be harmful). They are
// several GB that change every day, so every night they were uploaded again.
var skippedFiles = []string{"pagefile.sys", "hiberfil.sys", "swapfile.sys"}

// freeSkippedFiles marks the clusters of skippedFiles on the snapshot
// device dev as free in m and returns how many bytes that leaves out.
func freeSkippedFiles(dev string, m *clusterMap) (uint64, error) {
	var total uint64
	var errs []error
	for _, name := range skippedFiles {
		n, err := freeFile(dev+`\`+name, m, name == "hiberfil.sys")
		if err != nil && !keptQuietly(err) {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
		total += n
	}
	return total, errors.Join(errs...)
}

// keptQuietly tells the errors that are no problem for the copy: the file is
// missing, or Windows does not let it be opened on the snapshot (on some
// machines hiberfil.sys answers "Access is denied" even to SYSTEM). The file
// then stays in the image as it is, which only makes the copy a bit larger,
// so the copy is not marked with a warning for it.
func keptQuietly(err error) bool {
	return errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

// hiberHead is how much of the start of the hibernation file is stored as
// zeros (its header is in the first page).
const hiberHead = 64 << 10

func freeFile(path string, m *clusterMap, blankHead bool) (uint64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	// The link itself, never what it points to: the clusters of a file on
	// another volume would free unrelated clusters of this one.
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return 0, err
	}
	// Only the files Windows itself made (hidden and system), with a single
	// name: a hard link would share its clusters with a file that matters.
	const sysFile = windows.FILE_ATTRIBUTE_HIDDEN | windows.FILE_ATTRIBUTE_SYSTEM
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 ||
		info.FileAttributes&sysFile != sysFile || info.NumberOfLinks != 1 {
		return 0, errors.New("not the system's own file, kept")
	}
	extents, err := fileExtents(h)
	if err != nil {
		return 0, err
	}
	for _, e := range extents {
		if e.lcn+e.n > m.clusters || e.lcn+e.n < e.lcn {
			return 0, fmt.Errorf("clusters %d+%d outside the volume, kept", e.lcn, e.n)
		}
	}
	var freed uint64
	for _, e := range extents {
		m.free(e.lcn, e.n)
		freed += e.n * m.size
	}
	if blankHead {
		left := (hiberHead + m.size - 1) / m.size
		for _, e := range extents {
			if left == 0 {
				break
			}
			n := min(e.n, left)
			m.blank(e.lcn, n)
			freed -= n * m.size
			left -= n
		}
	}
	return freed, nil
}

// fileExtents lists where a file's clusters are on the volume
// (FSCTL_GET_RETRIEVAL_POINTERS). Sparse runs are left out.
func fileExtents(h windows.Handle) ([]extent, error) {
	var out []extent
	in := make([]byte, 8)
	buf := make([]byte, 64<<10)
	var vcn int64
	for {
		binary.LittleEndian.PutUint64(in, uint64(vcn)) // #nosec G115 -- a cluster number, never negative
		var n uint32
		err := windows.DeviceIoControl(h, fsctlGetRetrievalPointers, &in[0], uint32(len(in)), &buf[0], uint32(len(buf)), &n, nil) // #nosec G115 -- small buffers
		more := errors.Is(err, windows.ERROR_MORE_DATA)
		if errors.Is(err, windows.ERROR_HANDLE_EOF) {
			return out, nil // an empty file
		}
		if err != nil && !more {
			return nil, err
		}
		if n < 16 {
			return out, nil
		}
		count := binary.LittleEndian.Uint32(buf[0:4])
		start := int64(binary.LittleEndian.Uint64(buf[8:16])) // #nosec G115 -- NTFS cluster numbers fit
		for i := uint32(0); i < count && 16+int(i+1)*16 <= int(n); i++ {
			e := buf[16+i*16:]
			next := int64(binary.LittleEndian.Uint64(e[0:8])) // #nosec G115 -- NTFS cluster numbers fit
			lcn := int64(binary.LittleEndian.Uint64(e[8:16])) // #nosec G115 -- -1 marks a sparse run
			if lcn >= 0 && next > start {
				out = append(out, extent{uint64(lcn), uint64(next - start)}) // #nosec G115 -- checked above
			}
			start = next
		}
		if !more || count == 0 {
			return out, nil
		}
		vcn = start
	}
}

// filesAt names the files that own the given clusters of the NTFS volume
// vol (FSCTL_LOOKUP_STREAM_FROM_CLUSTER), so the warning about bad sectors
// says which files are damaged. Best effort, and only when there are bad
// sectors: the lookup reads the whole MFT once.
func filesAt(vol windows.Handle, clusters []uint64) []string {
	if len(clusters) == 0 {
		return nil
	}
	in := make([]byte, 8+8*len(clusters))
	binary.LittleEndian.PutUint32(in[4:8], uint32(len(clusters))) // #nosec G115 -- at most badClusterNames
	for i, c := range clusters {
		binary.LittleEndian.PutUint64(in[8+8*i:], c)
	}
	out, err := ioctl(vol, fsctlLookupStreamFromCluster, in, 64<<10)
	if err != nil {
		return nil
	}
	return parseStreamEntries(out)
}
