package server

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/imaging"
)

// Unirea fork (December 2026): files of a disk image downloaded through the
// API, so the portal's explorer can hand a firm one document from the copy
// without any of its computers being on.

// volumeFiles is what a download reads of a file system inside an image.
type volumeFiles interface {
	Stat(p string) (imaging.Entry, error)
	List(dir string) ([]imaging.Entry, error)
	// ReadEntry reads a file already listed, without listing its folder again.
	ReadEntry(e imaging.Entry) (io.Reader, error)
}

// maxZipDepth stops a walk through folders nested deeper than Windows paths
// can be (a damaged file system can link a folder into itself).
const maxZipDepth = 256

// ctxReader stops a copy when the request ends, between two reads.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
	err error // the reader's own failure, told apart from a client that went away
}

func (x *ctxReader) Read(b []byte) (int, error) {
	if err := x.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := x.r.Read(b)
	if err != nil && err != io.EOF {
		x.err = err
	}
	return n, err
}

// packedKinds are file types already compressed: deflating them again only
// spends the console's processor, so they go into the archive as they are.
var packedKinds = map[string]bool{
	".zip": true, ".rar": true, ".7z": true, ".gz": true, ".bz2": true, ".xz": true, ".zst": true, ".cab": true,
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".heic": true,
	".mp4": true, ".mov": true, ".mkv": true, ".avi": true, ".mp3": true, ".m4a": true,
	".docx": true, ".xlsx": true, ".pptx": true, ".odt": true, ".ods": true, ".pdf": true,
	".pst": false, // mail stores compress well
}

func zipMethod(name string) uint16 {
	if i := strings.LastIndexByte(name, '.'); i >= 0 && packedKinds[strings.ToLower(name[i:])] {
		return zip.Store
	}
	return zip.Deflate
}

// zipSafeName tells whether an NTFS name can be a component of a ZIP entry:
// no separators or parent references (a damaged or hostile file system could
// hold them), and no colon, which on NTFS names an alternate data stream
// ("report.docx:Zone.Identifier"), not a file.
func zipSafeName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, "/\\:\x00")
}

// imageComps splits an image path into its components.
func imageComps(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r == '\\' || r == '/' })
}

// commonFolder is the number of leading components of the deepest folder
// holding every path of sel (NTFS names ignore case), so ZIP entries keep
// the folders the paths were chosen in and nothing above them.
func commonFolder(sel []string) int {
	first := imageComps(sel[0])
	n := max(len(first)-1, 0)
	for _, p := range sel[1:] {
		c := imageComps(p)
		n = min(n, max(len(c)-1, 0))
		for i := 0; i < n; i++ {
			if !strings.EqualFold(c[i], first[i]) {
				n = i
				break
			}
		}
	}
	return n
}

// outermost drops the chosen paths that a chosen folder already holds, and
// the same path chosen twice, so nothing comes twice into the archive.
func outermost(entries []imaging.Entry) []imaging.Entry {
	// By whole names, ignoring case as NTFS does (lengths in bytes can differ between cases).
	inside := func(p, dir string) bool {
		pc, dc := imageComps(p), imageComps(dir)
		if len(pc) <= len(dc) {
			return false
		}
		for i := range dc {
			if !strings.EqualFold(pc[i], dc[i]) {
				return false
			}
		}
		return true
	}
	out := entries[:0:0]
	for i, e := range entries {
		keep := true
		for j, d := range entries {
			if i == j {
				continue
			}
			same := strings.EqualFold(strings.Join(imageComps(e.Path), `\`), strings.Join(imageComps(d.Path), `\`))
			if d.IsDir && inside(e.Path, d.Path) || j < i && same {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, e)
		}
	}
	return out
}

// streamVolumeFiles writes the chosen paths of an image volume: one file as
// it is, anything else as a ZIP archive. A file or folder that cannot be read
// does not stop the archive: it is named, with the reason, in a last entry
// called errorsName. It reports whether the response was begun.
func streamVolumeFiles(ctx context.Context, w http.ResponseWriter, v volumeFiles, sel []string, zipName, errorsName string) (bool, error) {
	if len(sel) == 0 {
		return false, apiErr(400, "choose at least one file or folder")
	}
	entries := make([]imaging.Entry, 0, len(sel))
	for _, p := range sel {
		// Every name on the way, not only the last: NTFS paths stop at a colon (a data stream).
		for _, c := range imageComps(p) {
			if !zipSafeName(c) {
				return false, apiErr(400, "%s cannot be downloaded", p)
			}
		}
		e, err := v.Stat(p)
		if err != nil {
			return false, apiErr(404, "%s", err)
		}
		if e.Path != `\` && !zipSafeName(e.Name) {
			return false, apiErr(400, "%s cannot be downloaded", e.Path)
		}
		entries = append(entries, e)
	}
	entries = outermost(entries)
	if len(entries) == 1 && !entries[0].IsDir {
		e := entries[0]
		rd, err := v.ReadEntry(e)
		if err != nil {
			return false, apiErr(409, "%s", err)
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": e.Name}))
		w.Header().Set("Content-Length", strconv.FormatInt(e.Size, 10))
		n, err := io.Copy(w, &ctxReader{ctx: ctx, r: rd})
		if err == nil && n != e.Size {
			err = fmt.Errorf("%s: %d of %d bytes read", e.Path, n, e.Size)
		}
		return true, err
	}
	paths := make([]string, len(entries))
	for i, e := range entries {
		paths[i] = e.Path
	}
	skip := commonFolder(paths)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": zipName}))
	zw := zip.NewWriter(w)
	var unreadable []string
	written := map[string]bool{} // lower-case names, so the list of errors takes a name of its own
	var add func(e imaging.Entry, name string, depth int) error
	add = func(e imaging.Entry, name string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.IsDir {
			if depth > maxZipDepth {
				unreadable = append(unreadable, e.Path+": folders nested too deep")
				return nil
			}
			children, err := v.List(e.Path)
			if err != nil {
				unreadable = append(unreadable, fmt.Sprintf("%s: %v", e.Path, err))
				return nil
			}
			if name != "" {
				written[strings.ToLower(name)] = true // a folder's name is taken too
			}
			if len(children) == 0 && name != "" {
				written[strings.ToLower(name+"/")] = true
				if _, err := zw.CreateHeader(&zip.FileHeader{Name: name + "/", Modified: e.ModTime}); err != nil {
					return err
				}
			}
			for _, c := range children {
				if strings.Contains(c.Name, ":") {
					continue // an alternate data stream of a file, not a file
				}
				if !zipSafeName(c.Name) {
					unreadable = append(unreadable, fmt.Sprintf("%s: name not allowed in an archive", c.Path))
					continue
				}
				child := c.Name
				if name != "" {
					child = name + "/" + c.Name
				}
				if err := add(c, child, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		rd, err := v.ReadEntry(e)
		if err != nil {
			unreadable = append(unreadable, fmt.Sprintf("%s: %v", e.Path, err))
			return nil
		}
		written[strings.ToLower(name)] = true
		zf, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zipMethod(e.Name), Modified: e.ModTime})
		if err != nil {
			return err
		}
		src := &ctxReader{ctx: ctx, r: rd}
		n, err := io.Copy(zf, src)
		switch {
		case err != nil && src.err == nil:
			return err // the client went away
		case err != nil:
			unreadable = append(unreadable, fmt.Sprintf("%s: incomplete in the archive: %v", e.Path, src.err))
		case n != e.Size:
			unreadable = append(unreadable, fmt.Sprintf("%s: incomplete in the archive: %d of %d bytes read", e.Path, n, e.Size))
		}
		return nil
	}
	for _, e := range entries {
		name := strings.Join(imageComps(e.Path)[skip:], "/")
		if err := add(e, name, 0); err != nil {
			return true, err
		}
	}
	if len(unreadable) > 0 {
		for written[strings.ToLower(errorsName)] {
			errorsName = "_" + errorsName
		}
		f, err := zw.Create(errorsName)
		if err != nil {
			return true, err
		}
		if _, err := io.WriteString(f, strings.Join(unreadable, "\r\n")+"\r\n"); err != nil {
			return true, err
		}
	}
	return true, zw.Close()
}

// errorsFileName checks the name the caller gives the list of files that
// could not be read: a plain file name, so it lands at the archive's top.
func errorsFileName(n string) (string, error) {
	if n == "" {
		return "UNREADABLE-FILES.txt", nil
	}
	if len(n) > 100 || !zipSafeName(n) || strings.ContainsAny(n, `*?"<>|`) {
		return "", errors.New("errors_file must be a plain file name")
	}
	return n, nil
}
