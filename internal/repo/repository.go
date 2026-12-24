package repo

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/restic/chunker"
)

// FormatVersion is the repository format this code writes.
const FormatVersion = 1

// DefaultPackSize is the target size of a pack file.
const DefaultPackSize = 16 << 20

// indexFlushPacks writes an intermediate index after this many packs so an
// interrupted backup does not leave too much unindexed data behind.
const indexFlushPacks = 32

// uploadsInFlight is how many packs upload at once (Unirea fork, 27 November
// 2026). One upload at a time, with reading and compression stopped while it
// ran, kept a first image copy at 12 MB/s whatever the line: the computer
// waited on the storage and the storage on the computer. Now reading and
// compression go on while up to this many packs upload; memory grows by as
// many packs (16 MiB each).
const uploadsInFlight = 4

// Config is stored unencrypted at "config". For encrypted repositories the
// chunker polynomial is kept in the key file instead.
type Config struct {
	Version           int       `json:"version"`
	ID                string    `json:"id"`
	Created           time.Time `json:"created"`
	ChunkerPolynomial string    `json:"chunker_polynomial,omitempty"`
	PackSize          int       `json:"pack_size"`
	Encryption        string    `json:"encryption,omitempty"`
}

// ErrNotInitialized means no config exists at the location.
var ErrNotInitialized = errors.New("repository not initialized")

// Repository stores deduplicated, compressed blobs in pack files.
type Repository struct {
	be  backend.Backend
	cfg Config
	pol chunker.Pol
	idx *Index

	enc *zstd.Encoder
	dec *zstd.Decoder
	// aead encrypts all stored data; nil for unencrypted repositories.
	aead cipher.AEAD

	mu         sync.Mutex
	pack       *packBuilder
	pending    map[BlobHandle]struct{}
	unindexed  []indexPack // packs uploaded since the last index write
	stats      WriteStats
	noCompress bool // store new blobs uncompressed (SetCompression("off"))

	// changed is signalled (with mu) when an upload ends or a reserved blob
	// reaches the pack.
	changed *sync.Cond
	// uploading counts the packs being uploaded in the background. A pack
	// is closed only when an upload is free, so none waits closed.
	uploading int
	// inflight holds the numbers of the uploads running; lastUpload is the
	// number of the latest one. Flush waits only for those started before.
	inflight   map[uint64]struct{}
	lastUpload uint64
	// reserving holds the numbers of the new blobs being compressed outside
	// the lock, not yet in the pack; lastReserve is the latest number. Flush
	// waits for those reserved before it began.
	reserving   map[uint64]struct{}
	lastReserve uint64
	// upErr is the first failed upload; every later write returns it.
	upErr error
	// loadedIndex names the index files r.idx was built from, so taking a
	// lock can tell whether somebody else changed them since.
	loadedIndex map[string]struct{}
	follow      bool       // see FollowNewBackups
	again       sync.Mutex // one index load at a time in lookupAgain
	// lockLost: a lock this repository held was not refreshed in time, so
	// another client may have deleted data it relies on.
	// sent holds the names of the packs and index files written since the last
	// prune of this session began.
	sent     sync.Map
	lockLost bool
	locks    map[*Lock]struct{} // held now
	// unreadable holds the blobs (BlobHandle) this session could not read
	// from any pack that lists them: SaveBlob stores them again instead of
	// counting them as known (Unirea fork).
	unreadable sync.Map
	// closed: Close was called; no more uploads start.
	closed bool
	// stopUploads cancels the background uploads (Close).
	uploadsDone context.Context
	stopUploads context.CancelFunc
}

// WriteStats counts what this session wrote to the backend.
type WriteStats struct {
	NewBlobs      int
	DupBlobs      int
	RawBytes      uint64 // uncompressed size of new blobs
	StoredBytes   uint64 // bytes uploaded in packs (excluding headers)
	PacksUploaded int
	// WrongInMemory counts the times a blob came out wrong when it was read
	// back before the upload and was made again (Unirea fork).
	WrongInMemory int
}

// Init creates a new repository at the backend location. With Password
// the repository is encrypted.
func Init(ctx context.Context, be backend.Backend, opts ...Option) (*Repository, error) {
	var o options
	for _, f := range opts {
		f(&o)
	}
	if _, err := be.Size(ctx, "config"); err == nil {
		return nil, errors.New("repository already initialized at " + be.Location())
	} else if !errors.Is(err, backend.ErrNotFound) {
		return nil, err
	}
	pol, err := chunker.RandomPolynomial()
	if err != nil {
		return nil, err
	}
	var rid [16]byte
	if _, err := rand.Read(rid[:]); err != nil {
		return nil, err
	}
	polStr := fmt.Sprintf("%x", uint64(pol))
	cfg := Config{
		Version:           FormatVersion,
		ID:                hex.EncodeToString(rid[:]),
		Created:           time.Now().UTC(),
		ChunkerPolynomial: polStr,
		PackSize:          DefaultPackSize,
	}
	var key []byte
	if o.password != "" {
		mk, err := createKey(ctx, be, o.password, polStr)
		if err != nil {
			return nil, fmt.Errorf("create key: %w", err)
		}
		key = mk.Key
		cfg.Encryption = EncryptionAES256GCM
		cfg.ChunkerPolynomial = ""
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := be.Save(ctx, "config", b); err != nil {
		return nil, fmt.Errorf("save config: %w", err)
	}
	return newRepository(be, cfg, polStr, key)
}

// Open loads the config and index of an existing repository. Encrypted
// repositories need the Password option.
func Open(ctx context.Context, be backend.Backend, opts ...Option) (*Repository, error) {
	var o options
	for _, f := range opts {
		f(&o)
	}
	b, err := be.Load(ctx, "config")
	if errors.Is(err, backend.ErrNotFound) {
		return nil, fmt.Errorf("%s: %w", be.Location(), ErrNotInitialized)
	}
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if cfg.Version != FormatVersion {
		return nil, fmt.Errorf("unsupported repository version %d", cfg.Version)
	}
	polStr, key := cfg.ChunkerPolynomial, []byte(nil)
	switch cfg.Encryption {
	case "":
	case EncryptionAES256GCM:
		mk, err := unlock(ctx, be, o.password)
		if err != nil {
			return nil, err
		}
		polStr, key = mk.ChunkerPolynomial, mk.Key
	default:
		return nil, fmt.Errorf("unsupported encryption %q", cfg.Encryption)
	}
	r, err := newRepository(be, cfg, polStr, key)
	if err != nil {
		return nil, err
	}
	if err := r.loadIndex(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

func newRepository(be backend.Backend, cfg Config, polStr string, key []byte) (*Repository, error) {
	var p uint64
	if _, err := fmt.Sscanf(polStr, "%x", &p); err != nil {
		return nil, fmt.Errorf("config: bad chunker polynomial: %w", err)
	}
	pol := chunker.Pol(p)
	if !pol.Irreducible() {
		return nil, errors.New("config: chunker polynomial is not irreducible")
	}
	if cfg.PackSize <= 0 {
		cfg.PackSize = DefaultPackSize
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(encoders()))
	if err != nil {
		return nil, err
	}
	// The decoder's memory is bounded: a damaged or tampered pack (in an
	// unencrypted repository nothing authenticates it) must not make a blob
	// expand into all the memory of the machine.
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(0), zstd.WithDecoderMaxMemory(maxBlobRaw), zstd.WithDecoderMaxWindow(32<<20))
	if err != nil {
		return nil, err
	}
	var aead cipher.AEAD
	if key != nil {
		var err error
		if aead, err = newAEAD(key); err != nil {
			return nil, err
		}
	}
	r := &Repository{
		aead:      aead,
		be:        be,
		cfg:       cfg,
		pol:       pol,
		idx:       newIndex(),
		enc:       enc,
		dec:       dec,
		pack:      &packBuilder{},
		pending:   map[BlobHandle]struct{}{},
		inflight:  map[uint64]struct{}{},
		reserving: map[uint64]struct{}{},
		locks:     map[*Lock]struct{}{},
	}
	r.changed = sync.NewCond(&r.mu)
	r.uploadsDone, r.stopUploads = context.WithCancel(context.Background())
	return r, nil
}

var errClosed = errors.New("repository closed")

// closeWait bounds how long Close waits for cancelled uploads: SFTP and SMB
// uploads ignore cancellation and stop only when the connection closes.
const closeWait = 30 * time.Second

// anyUpTo reports whether set holds a number up to n.
func anyUpTo(set map[uint64]struct{}, n uint64) bool {
	for v := range set {
		if v <= n {
			return true
		}
	}
	return false
}

// encoders is how many blobs compress at once, for callers saving from
// several goroutines (image backups). Each one holds its own state (34 MiB
// at the "max" level), so they are few.
func encoders() int { return min(4, max(1, runtime.GOMAXPROCS(0))) }

// waitLocked waits, with mu held, while busy reports true, or until ctx
// ends.
func (r *Repository) waitLocked(ctx context.Context, busy func() bool) error {
	if !busy() {
		return nil
	}
	stop := context.AfterFunc(ctx, func() {
		r.mu.Lock()
		r.changed.Broadcast()
		r.mu.Unlock()
	})
	defer stop()
	for busy() {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.changed.Wait()
	}
	return nil
}

func (r *Repository) Config() Config                 { return r.cfg }
func (r *Repository) Backend() backend.Backend       { return r.be }
func (r *Repository) Index() *Index                  { return r.idx }
func (r *Repository) ChunkerPolynomial() chunker.Pol { return r.pol }

// Stats returns write statistics for this session.
func (r *Repository) Stats() WriteStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}

func (r *Repository) loadIndex(ctx context.Context) error {
	names, err := r.be.List(ctx, "index")
	if err != nil {
		return fmt.Errorf("list index: %w", err)
	}
	return r.loadIndexFiles(ctx, names)
}

// refreshIndex loads the index again when its files changed since it was
// loaded. Lock calls it: a repository is opened before it waits for its lock,
// and meanwhile a prune can have deleted packs (a backup would then count
// their blobs as stored, and could never be restored) or a backup can have
// added some (a prune would then take them for garbage). Unirea fork, 22
// December 2026.
func (r *Repository) refreshIndex(ctx context.Context) error {
	names, err := r.be.List(ctx, "index")
	if err != nil {
		return fmt.Errorf("list index: %w", err)
	}
	r.mu.Lock()
	same := len(names) == len(r.loadedIndex)
	for _, n := range names {
		_, ok := r.loadedIndex[n]
		same = same && ok
	}
	r.mu.Unlock()
	if same {
		return nil
	}
	return r.loadIndexFiles(ctx, names)
}

// loadIndexFiles replaces the index in memory with the named index files.
func (r *Repository) loadIndexFiles(ctx context.Context, names []string) error {
	idx := newIndex()
	// Index files are loaded several at a time: a repository with a few
	// hundred GB has close to a thousand of them, and one request after
	// another took minutes over the network, so the first browse of a copy
	// in the console timed out (Unirea fork, 1 December 2026). They are
	// added in the listed order, as before: the first copy of a blob wins.
	type loaded struct {
		f    indexFile
		err  error
		done chan struct{}
	}
	ctx, cancel := context.WithCancel(ctx)
	// On an error the loaders are not waited for: a read on a backend that
	// ignores cancellation (SFTP, SMB) could hold Open up indefinitely. They
	// only fill their own slot and stop at the next file.
	defer cancel()
	slots := make([]loaded, len(names))
	for i := range slots {
		slots[i].done = make(chan struct{})
	}
	// At most indexWindow files are loaded ahead of the one being added, so
	// a slow first file does not leave the whole listing decoded in memory.
	window := make(chan struct{}, indexWindow)
	next := make(chan int)
	for range min(indexLoaders, len(names)) {
		go func() {
			for i := range next {
				slots[i].f, slots[i].err = r.loadIndexFile(ctx, names[i])
				close(slots[i].done)
			}
		}()
	}
	go func() {
		defer close(next)
		for i := range names {
			select {
			case window <- struct{}{}:
			case <-ctx.Done():
				return
			}
			select {
			case next <- i:
			case <-ctx.Done():
				return
			}
		}
	}()
	for i := range slots {
		select {
		case <-slots[i].done:
		case <-ctx.Done():
			return ctx.Err()
		}
		<-window
		if slots[i].err != nil {
			return slots[i].err
		}
		for _, p := range slots[i].f.Packs {
			idx.addPack(p.ID, p.Blobs)
		}
		slots[i].f = indexFile{} // what is added is not kept twice
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.unindexed { // uploaded by this session, not written yet
		idx.addPack(p.ID, p.Blobs)
	}
	r.idx.replace(idx)
	r.loadedIndex = make(map[string]struct{}, len(names))
	for _, n := range names {
		r.loadedIndex[n] = struct{}{}
	}
	return nil
}

// indexLoaders is how many index files are loaded at the same time, and
// indexWindow how far ahead of the one being added they may be.
const (
	indexLoaders = 16
	indexWindow  = 4 * indexLoaders
)

func (r *Repository) loadIndexFile(ctx context.Context, n string) (indexFile, error) {
	sealed, err := r.be.Load(ctx, n)
	if err != nil {
		return indexFile{}, fmt.Errorf("load %s: %w", n, err)
	}
	b, err := r.open(sealed)
	if err != nil {
		return indexFile{}, fmt.Errorf("%s: %w", n, err)
	}
	f, err := decodeIndexFile(b)
	if err != nil {
		return indexFile{}, fmt.Errorf("parse %s: %w", n, err)
	}
	return f, nil
}

// SaveBlob stores data unless an identical blob already exists. It returns
// the blob ID and whether new data was written. It is safe to call from
// several goroutines: compression and encryption run outside the lock, so
// they run in parallel. data is not kept after SaveBlob returns.
func (r *Repository) SaveBlob(ctx context.Context, t BlobType, data []byte) (ID, bool, error) {
	id := Hash(data)
	h := BlobHandle{Type: t, ID: id}

	r.mu.Lock()
	if r.upErr != nil {
		err := r.upErr
		r.mu.Unlock()
		return id, false, err
	}
	if r.closed {
		r.mu.Unlock()
		return id, false, errClosed
	}
	if _, ok := r.pending[h]; ok || r.Known(h) {
		r.stats.DupBlobs++
		r.mu.Unlock()
		return id, false, nil
	}
	r.unreadable.Delete(h) // a good copy is on its way
	// Reserved: the same data saved meanwhile counts as a duplicate, and
	// Flush waits until it is in the pack.
	r.pending[h] = struct{}{}
	r.lastReserve++
	res := r.lastReserve
	r.reserving[res] = struct{}{}
	enc, noCompress := r.enc, r.noCompress
	r.mu.Unlock()

	if noCompress {
		enc = nil
	}
	stored, rawLen, wrong, err := r.encodeChecked(enc, id, t, data)

	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.reserving, res)
	r.changed.Broadcast()
	r.stats.WrongInMemory += wrong
	if err != nil {
		if r.upErr == nil {
			r.upErr = err
		}
		return id, false, err
	}
	r.pack.add(t, id, stored, rawLen) // copies stored
	r.stats.NewBlobs++
	r.stats.RawBytes += uint64(len(data))
	r.stats.StoredBytes += uint64(len(stored))

	if r.pack.size() >= r.cfg.PackSize {
		if err := r.flushPackLocked(ctx, true); err != nil {
			return id, true, err
		}
	}
	return id, true, nil
}

// ErrMemory is data that changed in this computer's memory while it was being
// stored (Unirea fork, 23 December 2026). On a firm's PC two blobs were
// damaged before or right after encryption, so the storage kept, unharmed,
// data nobody could restore, and it was found weeks later.
var ErrMemory = errors.New("this computer changed the data while it was being stored: its memory (RAM) is probably faulty and must be tested")

// encodeTries is how often a blob is compressed and encrypted again when it
// does not read back as it was.
const encodeTries = 3

// encodeChecked compresses (unless enc is nil) and encrypts data, and reads
// the result back: only what a restore would get back right is stored. wrong
// counts the attempts that came out wrong.
func (r *Repository) encodeChecked(enc *zstd.Encoder, id ID, t BlobType, data []byte) (stored []byte, rawLen, wrong int, err error) {
	for {
		stored, rawLen = nil, len(data)
		if enc != nil {
			stored = enc.EncodeAll(data, nil)
		}
		if enc == nil || len(stored) >= len(data) {
			stored, rawLen = data, 0
		}
		stored = r.seal(stored)
		if afterEncode != nil {
			afterEncode(stored)
		}
		if _, err = r.decodeBlob(id, t, stored, uint32(rawLen)); err == nil { // #nosec G115 -- a blob is at most maxBlobRaw
			return stored, rawLen, wrong, nil
		}
		if wrong++; wrong == encodeTries {
			return nil, 0, wrong, fmt.Errorf("%w (%w)", ErrMemory, err)
		}
	}
}

// afterEncode lets a test damage a blob.
var afterEncode func(stored []byte)

// flushPackLocked waits (releasing the lock) for a free upload, then closes
// the current pack and uploads it in the background. With whenFull (saves)
// it does nothing if the pack is no longer full by then: another save sent
// it. Its blobs stay pending until the upload ends; they are then indexed.
// A failed upload is returned by every later write and by Flush. Giving up
// the wait (ctx ended) leaves the pack open and the repository usable.
//
// The upload outlives ctx's cancellation (keeping its values, such as the
// speed limiter): callers save under contexts that end with a partition or
// a folder, while the pack holds data of the whole run. Close stops it.
func (r *Repository) flushPackLocked(ctx context.Context, whenFull bool) error {
	if r.upErr != nil {
		return r.upErr
	}
	if r.closed {
		return errClosed
	}
	if err := r.waitLocked(ctx, func() bool { return r.uploading >= uploadsInFlight && r.upErr == nil }); err != nil {
		return err
	}
	if r.upErr != nil {
		return r.upErr
	}
	if r.closed {
		return errClosed
	}
	if len(r.pack.blobs) == 0 || (whenFull && r.pack.size() < r.cfg.PackSize) {
		return nil
	}
	data, packID, blobs, err := r.pack.finish(r.seal)
	if err != nil {
		r.upErr = err
		return err
	}
	r.pack = &packBuilder{}
	r.uploading++
	r.lastUpload++
	seq := r.lastUpload
	r.inflight[seq] = struct{}{}
	uctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(r.uploadsDone, cancel)
	go func() {
		defer cancel()
		defer stop()
		r.uploadPack(uctx, seq, packID, data, blobs)
	}()
	if len(r.unindexed) >= indexFlushPacks {
		return r.writeIndexLocked(ctx)
	}
	return nil
}

func (r *Repository) uploadPack(ctx context.Context, seq uint64, packID ID, data []byte, blobs []PackedBlob) {
	r.mu.Lock()
	failed := r.upErr != nil // the run fails anyway: nothing more is sent
	r.mu.Unlock()
	var err error
	if !failed {
		// It may have waited here for minutes on a slow line.
		if Hash(data) != packID {
			err = ErrMemory
		} else {
			err = r.be.Save(ctx, packName(packID), data)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uploading--
	delete(r.inflight, seq)
	r.changed.Broadcast()
	if failed {
		return
	}
	if err != nil {
		if r.upErr == nil {
			r.upErr = fmt.Errorf("upload pack %s: %w", packID.Short(), err)
		}
		return
	}
	r.sent.Store(packName(packID), true)
	r.idx.addPack(packID, blobs)
	for _, b := range blobs {
		delete(r.pending, BlobHandle{Type: b.Type, ID: b.ID})
	}
	r.unindexed = append(r.unindexed, indexPack{ID: packID, Blobs: blobs})
	r.stats.PacksUploaded++
}

func (r *Repository) writeIndexLocked(ctx context.Context) error {
	if len(r.unindexed) == 0 {
		return nil
	}
	name, err := r.saveIndexFile(ctx, r.unindexed)
	if err != nil {
		return err
	}
	if r.loadedIndex == nil {
		r.loadedIndex = map[string]struct{}{}
	}
	r.loadedIndex[name] = struct{}{}
	r.unindexed = nil
	return nil
}

// Flush uploads the current pack, waits for it and the uploads before it and
// writes an index for all new packs. It must be called before a snapshot referencing
// new blobs is saved.
func (r *Repository) Flush(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Saves begun meanwhile are not waited for: they could go on forever.
	reservedTo := r.lastReserve
	if err := r.waitLocked(ctx, func() bool { return anyUpTo(r.reserving, reservedTo) }); err != nil {
		return err
	}
	if err := r.flushPackLocked(ctx, false); err != nil {
		return err
	}
	// Uploads started by saves going on meanwhile are not waited for.
	upTo := r.lastUpload
	if err := r.waitLocked(ctx, func() bool { return anyUpTo(r.inflight, upTo) }); err != nil {
		return err
	}
	if r.upErr != nil {
		return r.upErr
	}
	return r.writeIndexLocked(ctx)
}

// LoadBlob reads, decompresses and verifies a blob.
func (r *Repository) LoadBlob(ctx context.Context, t BlobType, id ID) ([]byte, error) {
	h := BlobHandle{Type: t, ID: id}
	loc, ok := r.idx.Lookup(h)
	if !ok && r.follow {
		loc, ok = r.lookupAgain(ctx, h)
	}
	if !ok {
		return nil, fmt.Errorf("%s blob %s not found in index", t, id.Short())
	}
	b, err := r.loadAt(ctx, h, loc)
	if err == nil || ctx.Err() != nil {
		return b, err
	}
	if errors.Is(err, backend.ErrNotFound) {
		// A prune moved the blob after this session loaded the index (the
		// console keeps repositories open without a lock).
		if r.refreshIndex(ctx) == nil {
			if l, ok := r.idx.Lookup(h); ok && l != loc {
				if b, err := r.loadAt(ctx, h, l); err == nil {
					return b, nil
				}
			}
		}
	}
	// The pack is lost or damaged: another one may have the same data.
	for _, l := range r.idx.copies(h) {
		if b, err := r.loadAt(ctx, h, l); err == nil {
			return b, nil
		}
	}
	if ctx.Err() == nil {
		r.unreadable.Store(h, struct{}{})
	}
	return nil, err
}

// FollowNewBackups makes a session that only reads (the console's) load the
// index again when a blob is missing from it. Not for one that writes: the
// reload would bring back packs it found missing. Call it right after Open.
func (r *Repository) FollowNewBackups() { r.follow = true }

// lookupAgain looks for a blob the index does not have after loading the index
// again, if its files changed: the console keeps a repository open while
// backups add to it, and a backup made since could not be browsed (Unirea
// fork, 24 December 2026). One load at a time: the others waiting here find
// the blob in what it brought.
func (r *Repository) lookupAgain(ctx context.Context, h BlobHandle) (Location, bool) {
	r.again.Lock()
	defer r.again.Unlock()
	if loc, ok := r.idx.Lookup(h); ok {
		return loc, true
	}
	if r.refreshIndex(ctx) != nil {
		return Location{}, false
	}
	return r.idx.Lookup(h)
}

// Known reports whether the storage has the blob, as far as this session
// knows: the index lists it and no attempt to read it failed.
func (r *Repository) Known(h BlobHandle) bool {
	if _, bad := r.unreadable.Load(h); bad {
		return false
	}
	return r.idx.Has(h)
}

func (r *Repository) loadAt(ctx context.Context, h BlobHandle, loc Location) ([]byte, error) {
	stored, err := r.be.LoadRange(ctx, packName(loc.Pack), int64(loc.Offset), int(loc.Length))
	if err != nil {
		return nil, err
	}
	return r.decodeBlob(h.ID, h.Type, stored, loc.Raw)
}

// packSizes returns the packs on the storage with their sizes (-1: unknown),
// once it is sure that the packs the index lists and the storage does not are
// really gone: a listing cut short must not make good data count as lost.
func (r *Repository) packSizes(ctx context.Context) (map[ID]int64, error) {
	sizes, err := backend.ListSizes(ctx, r.be, "data")
	if err != nil {
		return nil, err
	}
	out := make(map[ID]int64, len(sizes))
	for n, size := range sizes {
		if id, err := ParseID(n[strings.LastIndex(n, "/")+1:]); err == nil {
			out[id] = size
		}
	}
	for p := range r.idx.Packs() {
		if _, ok := out[p]; ok {
			continue
		}
		_, err := r.be.Size(ctx, packName(p))
		if err == nil {
			return nil, errors.New("the storage listed only a part of the data packs")
		}
		if !errors.Is(err, backend.ErrNotFound) {
			return nil, fmt.Errorf("look for pack %s: %w", p.Short(), err)
		}
	}
	return out, nil
}

// askSizes fills in the unknown sizes of the packs the index lists, several
// at a time.
func (r *Repository) askSizes(ctx context.Context, sizes map[ID]int64) error {
	var unknown []ID
	for p := range r.idx.Packs() {
		if size, ok := sizes[p]; ok && size < 0 {
			unknown = append(unknown, p)
		}
	}
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
		next  int
	)
	for range min(8, len(unknown)) {
		wg.Go(func() {
			for {
				mu.Lock()
				if first != nil || next == len(unknown) {
					mu.Unlock()
					return
				}
				p := unknown[next]
				next++
				mu.Unlock()
				size, err := r.be.Size(ctx, packName(p))
				mu.Lock()
				if err == nil {
					sizes[p] = size
				} else if first == nil {
					first = fmt.Errorf("size of pack %s: %w", p.Short(), err)
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return first
}

// ForgetMissingPacks takes the data that is listed in the index but not on
// the storage (packs lost or cut short) out of the index in memory, so a
// backup stores it again instead of counting it as already there. Call it,
// under a lock, before a backup. It returns how many packs were affected.
func (r *Repository) ForgetMissingPacks(ctx context.Context) (int, error) {
	sizes, err := r.packSizes(ctx)
	if err != nil {
		return 0, err
	}
	if err := r.askSizes(ctx, sizes); err != nil {
		return 0, err
	}
	return r.idx.forget(func(p ID, _ BlobType, end int64) bool {
		size, ok := sizes[p]
		return !ok || size >= 0 && end > size
	}), nil
}

func (r *Repository) decodeBlob(id ID, t BlobType, stored []byte, raw uint32) ([]byte, error) {
	data, err := r.open(stored)
	if err != nil {
		return nil, fmt.Errorf("%s blob %s: %w", t, id.Short(), err)
	}
	if raw > 0 {
		if raw > maxBlobRaw {
			return nil, fmt.Errorf("%s blob %s: invalid size %d", t, id.Short(), raw)
		}
		// A frame that announces another size than the index is not decoded:
		// the decoder would reserve memory for the announced size.
		var h zstd.Header
		if h.Decode(data) == nil && h.HasFCS && h.FrameContentSize != uint64(raw) {
			return nil, fmt.Errorf("%s blob %s: size does not match the index", t, id.Short())
		}
		// The size comes from the index; reserve at most 16 MiB up front.
		data, err = r.dec.DecodeAll(data, make([]byte, 0, min(raw, 16<<20)))
		if err != nil {
			return nil, fmt.Errorf("%s blob %s: decompress: %w", t, id.Short(), err)
		}
		if len(data) != int(raw) {
			return nil, fmt.Errorf("%s blob %s: size does not match the index", t, id.Short())
		}
	}
	if Hash(data) != id {
		return nil, fmt.Errorf("%s blob %s: hash mismatch (data corrupted)", t, id.Short())
	}
	return data, nil
}

// ReadPackHeader returns the blob list stored inside a pack.
func (r *Repository) ReadPackHeader(ctx context.Context, pack ID) ([]PackedBlob, error) {
	name := packName(pack)
	tr, err := r.be.LoadRange(ctx, name, -packTrailerLen, packTrailerLen)
	if err != nil {
		return nil, err
	}
	hl := binary.LittleEndian.Uint32(tr)
	if hl == 0 || hl > maxPackHeader {
		return nil, fmt.Errorf("pack %s: invalid header length %d", pack.Short(), hl)
	}
	hdr, err := r.be.LoadRange(ctx, name, -int64(packTrailerLen+hl), int(hl))
	if err != nil {
		return nil, err
	}
	if hdr, err = r.open(hdr); err != nil {
		return nil, fmt.Errorf("pack %s header: %w", pack.Short(), err)
	}
	return parsePackHeader(hdr)
}

// ListPacks returns the IDs of all pack files present in the backend.
func (r *Repository) ListPacks(ctx context.Context) ([]ID, error) {
	names, err := r.be.List(ctx, "data")
	if err != nil {
		return nil, err
	}
	var out []ID
	for _, n := range names {
		id, err := ParseID(n[strings.LastIndex(n, "/")+1:])
		if err != nil {
			continue
		}
		out = append(out, id)
	}
	return out, nil
}

// VerifyPack downloads a whole pack, checks its name hash, and verifies every
// blob listed in its header.
func (r *Repository) VerifyPack(ctx context.Context, pack ID) (int, error) {
	data, err := r.be.Load(ctx, packName(pack))
	if err != nil {
		return 0, err
	}
	if Hash(data) != pack {
		return 0, fmt.Errorf("pack %s: content hash mismatch", pack.Short())
	}
	if len(data) < packTrailerLen {
		return 0, fmt.Errorf("pack %s: too short", pack.Short())
	}
	hl := int(binary.LittleEndian.Uint32(data[len(data)-packTrailerLen:]))
	if hl <= 0 || hl > len(data)-packTrailerLen {
		return 0, fmt.Errorf("pack %s: invalid header length", pack.Short())
	}
	hdrStart := len(data) - packTrailerLen - hl
	hdr, err := r.open(data[hdrStart : len(data)-packTrailerLen])
	if err != nil {
		return 0, fmt.Errorf("pack %s header: %w", pack.Short(), err)
	}
	blobs, err := parsePackHeader(hdr)
	if err != nil {
		return 0, fmt.Errorf("pack %s: %w", pack.Short(), err)
	}
	for _, b := range blobs {
		end := int(b.Offset) + int(b.Length)
		if end > hdrStart {
			return 0, fmt.Errorf("pack %s: blob %s out of bounds", pack.Short(), b.ID.Short())
		}
		if _, err := r.decodeBlob(b.ID, b.Type, data[b.Offset:end], b.Raw); err != nil {
			return 0, fmt.Errorf("pack %s: %w", pack.Short(), err)
		}
	}
	return len(blobs), nil
}

// SaveJSON stores v as JSON at dir/<sha256> and returns the ID.
func (r *Repository) saveJSONFile(ctx context.Context, dir string, v any) (ID, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return ID{}, err
	}
	sealed := r.seal(b)
	id := Hash(sealed)
	return id, r.be.Save(ctx, dir+"/"+id.String(), sealed)
}

// SaveSnapshot stores a snapshot. Call Flush first.
func (r *Repository) SaveSnapshot(ctx context.Context, sn *Snapshot) (ID, error) {
	if err := r.lockErr(); err != nil {
		return ID{}, err
	}
	id, err := r.saveJSONFile(ctx, "snapshots", sn)
	if err == nil {
		sn.ID = id
	}
	return id, err
}

// LoadSnapshot loads a snapshot by full ID or unique prefix, or "latest".
func (r *Repository) LoadSnapshot(ctx context.Context, ref string) (*Snapshot, error) {
	if ref == "latest" {
		sns, err := r.ListSnapshots(ctx)
		if err != nil {
			return nil, err
		}
		if len(sns) == 0 {
			return nil, errors.New("repository has no snapshots")
		}
		return sns[len(sns)-1], nil
	}
	names, err := r.be.List(ctx, "snapshots")
	if err != nil {
		return nil, err
	}
	var match string
	for _, n := range names {
		base := n[strings.LastIndex(n, "/")+1:]
		if strings.HasPrefix(base, ref) {
			if match != "" {
				return nil, fmt.Errorf("snapshot prefix %q is ambiguous", ref)
			}
			match = n
		}
	}
	if match == "" {
		return nil, fmt.Errorf("snapshot %q not found", ref)
	}
	return r.loadSnapshotFile(ctx, match)
}

func (r *Repository) loadSnapshotFile(ctx context.Context, name string) (*Snapshot, error) {
	sealed, err := r.be.Load(ctx, name)
	if err != nil {
		return nil, err
	}
	id := Hash(sealed)
	if base := name[strings.LastIndex(name, "/")+1:]; base != id.String() {
		return nil, fmt.Errorf("snapshot %s: content hash mismatch", base)
	}
	b, err := r.open(sealed)
	if err != nil {
		return nil, fmt.Errorf("snapshot %s: %w", id.Short(), err)
	}
	var sn Snapshot
	if err := json.Unmarshal(b, &sn); err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	sn.ID = id
	return &sn, nil
}

// ListSnapshots returns all snapshots sorted by time (oldest first).
func (r *Repository) ListSnapshots(ctx context.Context) ([]*Snapshot, error) {
	names, err := r.be.List(ctx, "snapshots")
	if err != nil {
		return nil, err
	}
	var out []*Snapshot
	for _, n := range names {
		sn, err := r.loadSnapshotFile(ctx, n)
		if err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, nil
}

// SaveTree stores a directory tree blob.
func (r *Repository) SaveTree(ctx context.Context, t *Tree) (ID, error) {
	b, err := json.Marshal(t)
	if err != nil {
		return ID{}, err
	}
	id, _, err := r.SaveBlob(ctx, TreeBlob, b)
	return id, err
}

// LoadTree loads a directory tree blob.
func (r *Repository) LoadTree(ctx context.Context, id ID) (*Tree, error) {
	b, err := r.LoadBlob(ctx, TreeBlob, id)
	if err != nil {
		return nil, err
	}
	var t Tree
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("tree %s: %w", id.Short(), err)
	}
	return &t, nil
}

// Close releases resources. It does not flush: uploads still running (the
// run failed or was stopped before Flush) are cancelled and waited for.
//
// Uploads that ignore cancellation (SFTP, SMB) end when the backend closes,
// so the backend is closed first; Close waits at most closeWait in all.
// Saves after Close fail.
func (r *Repository) Close() error {
	if r.stopUploads == nil {
		_ = r.enc.Close()
		r.dec.Close()
		return r.be.Close()
	}
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.stopUploads()
	wait, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	// SMB closes over the network: an unanswering server must not hold the
	// agent either.
	beClosed := make(chan error, 1)
	go func() { beClosed <- r.be.Close() }()
	var err error
	select {
	case err = <-beClosed:
	case <-wait.Done():
		err = fmt.Errorf("close %s: %w", r.be.Location(), wait.Err())
	}
	r.mu.Lock()
	_ = r.waitLocked(wait, func() bool { return r.uploading > 0 })
	left := r.uploading
	r.mu.Unlock()
	if left == 0 {
		// Callers close once their saves are over.
		_ = r.enc.Close()
		r.dec.Close()
	}
	return err
}

// saveIndexFile writes an index file for packs and returns its name.
func (r *Repository) saveIndexFile(ctx context.Context, packs []indexPack) (string, error) {
	b, err := encodeIndexFile(packs)
	if err != nil {
		return "", err
	}
	sealed := r.seal(b)
	name := "index/" + Hash(sealed).String()
	if err := r.be.Save(ctx, name, sealed); err != nil {
		return "", fmt.Errorf("save index: %w", err)
	}
	r.sent.Store(name, true)
	return name, nil
}

// BlobLength returns the plaintext length of an indexed data blob.
func (r *Repository) BlobLength(id ID) (int, bool) {
	l, ok := r.idx.Lookup(BlobHandle{Type: DataBlob, ID: id})
	if !ok {
		return 0, false
	}
	if l.Raw > 0 {
		return int(l.Raw), true
	}
	n := int(l.Length)
	if r.aead != nil {
		n -= r.aead.NonceSize() + r.aead.Overhead()
	}
	return n, true
}

// Compression levels of new data (Job options): "" is the default.
const (
	CompressionDefault = ""
	CompressionOff     = "off"
	CompressionFast    = "fast"
	CompressionMax     = "max"
)

// SetCompression chooses how new blobs are compressed. Reading never
// depends on it: every blob records whether it is compressed.
func (r *Repository) SetCompression(level string) error {
	var lvl zstd.EncoderLevel
	switch level {
	case CompressionDefault:
		lvl = zstd.SpeedDefault
	case CompressionFast:
		lvl = zstd.SpeedFastest
	case CompressionMax:
		lvl = zstd.SpeedBestCompression
	case CompressionOff:
		r.mu.Lock()
		r.noCompress = true
		r.mu.Unlock()
		return nil
	default:
		return fmt.Errorf("unknown compression level %q", level)
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(lvl), zstd.WithEncoderConcurrency(encoders()))
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.enc, r.noCompress = enc, false
	r.mu.Unlock()
	return nil
}
