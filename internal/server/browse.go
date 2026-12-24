package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
)

// repoCache keeps repositories and image volumes open for a while so that
// browsing an image does not reload the index on every click.
type repoCache struct {
	mu    sync.Mutex
	repos map[string]*cachedRepo
	vols  map[string]*cachedVolume
	vm    map[string]*cachedVMDisk
}

type cachedRepo struct {
	r    *repo.Repository
	used time.Time
	// Unirea fork: a download can read a copy for hours. A repository closes
	// only when no request uses it (active) and every volume opened on it is
	// closed (vols); one dropped meanwhile (retired) closes at that moment.
	active  int
	vols    int
	retired bool
}

type cachedVolume struct {
	v       *imaging.Volume
	p       *repo.PartitionImage
	repo    *cachedRepo // the repository it reads, held until the volume is closed
	used    time.Time
	active  int
	retired bool // out of the cache: closed when the last request ends
}

const cacheTTL = 10 * time.Minute

// maxIdleVolumes bounds the image volumes kept open while no request uses
// them (Unirea fork, December 2026). Each holds its block map (about 48 MB for
// a 1.5 TB disk) and up to 80 MB of cached blocks, and clicking through the
// copies of a timeline opened a new one each time, all kept for cacheTTL: a
// console with large disks ran out of memory. Volumes in use do not count.
const maxIdleVolumes = 3

func newRepoCache() *repoCache {
	return &repoCache{repos: map[string]*cachedRepo{}, vols: map[string]*cachedVolume{}}
}

// runAll runs closers outside the cache lock.
func runAll(closers []func()) {
	for _, f := range closers {
		f()
	}
}

// done tells whether a retired repository can close now. The caller holds c.mu.
func (cr *cachedRepo) done() bool { return cr.retired && cr.active == 0 && cr.vols == 0 }

func (cr *cachedRepo) close() { _ = cr.r.Close() }

// closeVolume stops a volume's loads, then lets its repository go. It runs
// outside c.mu.
func (c *repoCache) closeVolume(cv *cachedVolume) {
	cv.v.Close()
	c.mu.Lock()
	cv.repo.vols--
	last := cv.repo.done()
	c.mu.Unlock()
	if last {
		cv.repo.close()
	}
}

// drop forgets a repository (before it is changed outside the cache).
func (c *repoCache) drop(url string) {
	c.mu.Lock()
	cr, ok := c.repos[url]
	if !ok {
		c.mu.Unlock()
		return
	}
	delete(c.repos, url)
	cr.retired = true
	var closers []func()
	for k, v := range c.vols {
		if v.repo != cr {
			continue
		}
		delete(c.vols, k)
		v.retired = true
		if v.active == 0 {
			closers = append(closers, func() { c.closeVolume(v) })
		}
	}
	if cr.done() {
		closers = append(closers, cr.close)
	}
	c.mu.Unlock()
	runAll(closers)
}

// expire takes out what has not been used for cacheTTL and nobody uses
// now; the caller runs the returned closers after unlocking.
func (c *repoCache) expire() []func() {
	var closers []func()
	for k, v := range c.vols {
		if v.active == 0 && time.Since(v.used) > cacheTTL {
			delete(c.vols, k)
			v.retired = true
			closers = append(closers, func() { c.closeVolume(v) })
		}
	}
	closers = append(closers, c.trimIdle()...)
	inUse := map[*cachedRepo]bool{}
	for _, v := range c.vols {
		inUse[v.repo] = true
	}
	for k, r := range c.repos {
		// An idle repository leaves the cache in the same pass as its volumes,
		// and closes with the last of them. It used to wait for the next pass:
		// the first visit after days then got it with its old index, which
		// does not know the backups made since ("not found in index"), and
		// every new try within cacheTTL kept it (Unirea fork, 24 December 2026).
		if r.active == 0 && !inUse[r] && time.Since(r.used) > cacheTTL {
			delete(c.repos, k)
			r.retired = true
			if r.vols == 0 {
				closers = append(closers, r.close)
			}
		}
	}
	return closers
}

// trimIdle closes the least recently used idle volumes beyond
// maxIdleVolumes. The caller holds c.mu and runs the closers after unlocking.
func (c *repoCache) trimIdle() []func() {
	type idle struct {
		key string
		v   *cachedVolume
	}
	var list []idle
	for k, v := range c.vols {
		if v.active == 0 {
			list = append(list, idle{k, v})
		}
	}
	if len(list) <= maxIdleVolumes {
		return nil
	}
	slices.SortFunc(list, func(a, b idle) int { return a.v.used.Compare(b.v.used) })
	var closers []func()
	for _, x := range list[:len(list)-maxIdleVolumes] {
		delete(c.vols, x.key)
		x.v.retired = true
		v := x.v
		closers = append(closers, func() { c.closeVolume(v) })
	}
	return closers
}

// release ends one request's use of a volume (or none) and its repository.
func (c *repoCache) release(cv *cachedVolume, cr *cachedRepo) {
	c.mu.Lock()
	var closers []func()
	now := time.Now()
	if cv != nil {
		cv.active--
		cv.used = now
		if cv.retired && cv.active == 0 {
			closers = append(closers, func() { c.closeVolume(cv) })
		}
	}
	cr.active--
	cr.used = now
	if cr.done() {
		closers = append(closers, cr.close)
	}
	closers = append(closers, c.trimIdle()...)
	c.mu.Unlock()
	runAll(closers)
}

// ErrBrowseLocal means the repository lives on the agent's own disk.
var ErrBrowseLocal = errors.New("this backup is stored on a local path of the agent; the console can only browse backups on network storage (SFTP, S3 or SMB)")

// repo returns the cached repository, in use until ctx (the request's) is
// done: a download longer than cacheTTL had it closed by the next visitor
// (Unirea fork).
func (c *repoCache) repo(ctx context.Context, t Target, url string) (*repo.Repository, error) {
	cr, err := c.openRepo(ctx, t, url, ctx.Done() != nil)
	if err != nil {
		return nil, err
	}
	if ctx.Done() != nil {
		context.AfterFunc(ctx, func() { c.release(nil, cr) })
	}
	return cr.r, nil
}

// openRepo returns the cached repository, opening it if needed; with lease,
// it counts as in use until release.
func (c *repoCache) openRepo(ctx context.Context, t Target, url string, lease bool) (*cachedRepo, error) {
	c.mu.Lock()
	closers := c.expire()
	defer runAll(closers)
	defer c.mu.Unlock()
	if cr, ok := c.repos[url]; ok {
		cr.used = time.Now()
		if lease {
			cr.active++
		}
		return cr, nil
	}
	if t.Kind == "local" || t.Kind == "usb" {
		return nil, ErrBrowseLocal
	}
	// The repository is used for many requests; do not tie it to one.
	be, err := backend.Open(context.WithoutCancel(ctx), url, backend.Options{
		SFTPPassword: t.SFTPPassword, SFTPKeyFile: "", SFTPHostKey: t.SFTPHostKey,
		S3AccessKey: t.S3AccessKey, S3SecretKey: t.S3SecretKey, S3Region: t.S3Region, S3LockDays: t.S3LockDays,
		SMBPassword: t.SMBPassword, SMBDomain: t.SMBDomain,
		HardenedKey: t.HardenedKey, HardenedFingerprint: t.HardenedFingerprint,
		AzureKey: t.AzureKey, AzureSAS: t.AzureSAS,
	})
	if err != nil {
		return nil, fmt.Errorf("connect to storage: %w", err)
	}
	r, err := repo.Open(context.WithoutCancel(ctx), be, repo.Password(t.RecoveryKey))
	if err != nil {
		_ = be.Close()
		return nil, fmt.Errorf("open repository: %w", err)
	}
	r.FollowNewBackups() // the console only reads through it
	cr := &cachedRepo{r: r, used: time.Now()}
	if lease {
		cr.active = 1
	}
	c.repos[url] = cr
	return cr, nil
}

// imageVolumeReadAhead is how many 1 MiB blocks a forward read of a volume
// the console opens loads ahead from storage (Unirea fork): far from the
// storage, one block at a time ran at about 1 MB/s.
const imageVolumeReadAhead = 16

// imageVolume opens partition part of the image produced by backup run run.
// The volume stays in use until release is called; release is never nil.
func (s *Server) imageVolume(ctx context.Context, run Run, part int) (*imaging.Volume, *repo.PartitionImage, func(), error) {
	none := func() {}
	if run.Kind != api.KindImageBackup || run.SnapshotID == "" {
		return nil, nil, none, errors.New("run has no disk image")
	}
	if run.TargetID == nil {
		return nil, nil, none, errors.New("storage target was deleted")
	}
	c := s.cache
	// The repository is part of the key: two repositories never share a cached volume.
	key := fmt.Sprintf("%s|%s/%d", run.RepoURL, run.SnapshotID, part)
	use := func(cv *cachedVolume, cr *cachedRepo) func() {
		var once sync.Once
		return func() { once.Do(func() { c.release(cv, cr) }) }
	}
	c.mu.Lock()
	if cv, ok := c.vols[key]; ok {
		now := time.Now()
		cv.active++
		cv.used = now
		cv.repo.active++
		cv.repo.used = now
		c.mu.Unlock()
		return cv.v, cv.p, use(cv, cv.repo), nil
	}
	c.mu.Unlock()

	t, err := s.store.GetTarget(ctx, *run.TargetID)
	if err != nil {
		return nil, nil, none, errors.New("storage target was deleted")
	}
	if t.SFTPKey != "" {
		return nil, nil, none, errors.New("browsing storage that uses SSH key authentication is not supported yet")
	}
	cr, err := c.openRepo(ctx, t, run.RepoURL, true)
	if err != nil {
		return nil, nil, none, err
	}
	sn, err := cr.r.LoadSnapshot(ctx, run.SnapshotID)
	if err != nil {
		c.release(nil, cr)
		return nil, nil, none, err
	}
	var p *repo.PartitionImage
	var v *imaging.Volume
	if hv, ok := s.hostedVolumes(ctx, run)[part]; ok {
		p, v, err = imaging.OpenHostedVolume(context.WithoutCancel(ctx), cr.r, sn, part, hv.Size)
	} else {
		p, v, err = imaging.OpenSnapshotVolume(context.WithoutCancel(ctx), cr.r, sn, part)
	}
	if err != nil {
		c.release(nil, cr)
		return nil, nil, none, err
	}
	v.SetReadAhead(imageVolumeReadAhead)
	c.mu.Lock()
	if old, ok := c.vols[key]; ok && old.repo == cr {
		// Opened by another request meanwhile, on the same repository: use that one.
		old.active++
		old.used = time.Now()
		c.mu.Unlock()
		v.Close()
		return old.v, old.p, use(old, cr), nil
	}
	cv := &cachedVolume{v: v, p: p, repo: cr, used: time.Now(), active: 1}
	cr.vols++
	if cr.retired {
		// The repository was dropped while the volume opened: this request
		// keeps it to itself, and it closes when the request ends.
		cv.retired = true
	} else {
		c.vols[key] = cv
	}
	c.mu.Unlock()
	return v, p, use(cv, cr), nil
}

type crumb struct{ Name, Path string }

func crumbs(p string) []crumb {
	out := []crumb{{Name: "root", Path: `\`}}
	cur := ""
	for _, s := range strings.Split(strings.Trim(p, `\`), `\`) {
		if s == "" {
			continue
		}
		cur += `\` + s
		out = append(out, crumb{Name: s, Path: cur})
	}
	return out
}

func (s *Server) handleBrowse(w http.ResponseWriter, r *http.Request, user string) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	run, err := s.store.GetRun(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	part, perr := strconv.Atoi(r.URL.Query().Get("part"))
	disks := imageDetails(run)
	if perr != nil {
		// No partition given: the first one with files.
	first:
		for _, d := range disks {
			for _, p := range d.Partitions {
				if p.Included && p.FileSystem == "NTFS" {
					part = imaging.PartRef(d.Index, p.Number)
					break first
				}
			}
		}
	}
	img, num := imaging.SplitPartRef(part)
	label := strconv.Itoa(num)
	if len(disks) > 1 && img < len(disks) {
		label = fmt.Sprintf("%d (%s %d)", num, requestLanguage(r).T("disk"), disks[img].Number)
	}
	dir := imaging.CleanPath(r.URL.Query().Get("path"))
	data := map[string]any{"Run": run, "Part": part, "PartLabel": label, "Path": dir, "Crumbs": crumbs(dir)}
	v, p, release, err := s.imageVolume(r.Context(), run, part)
	if err == nil {
		data["Partition"] = p
		var entries []imaging.Entry
		entries, err = v.List(dir)
		data["Entries"] = entries
	}
	release()
	agents, aerr := s.store.ListAgents(r.Context())
	if aerr != nil {
		s.serverError(w, aerr)
		return
	}
	data["Agents"] = agents
	pd := pageData{Title: fmt.Sprintf("Browse image #%d", run.ID), Nav: "runs", User: user, Data: data}
	if err != nil {
		pd.Error = err.Error()
	}
	s.render(w, r, "browse", pd)
}

func (s *Server) handleFilesRestore(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	_ = r.ParseForm()
	part, _ := strconv.Atoi(r.FormValue("part"))
	back := fmt.Sprintf("/runs/%d/browse?", id) + url.Values{"part": {strconv.Itoa(part)}, "path": {r.FormValue("path")}}.Encode()
	paths := r.Form["sel"]
	if len(paths) == 0 {
		redirectErr(w, r, back, errors.New("tick the files and folders to restore"))
		return
	}
	target := strings.TrimSpace(r.FormValue("target"))
	if r.FormValue("mode") == "original" {
		target = ""
	} else if target == "" {
		redirectErr(w, r, back, errors.New("enter a folder to restore into, or choose original location"))
		return
	}
	rid, err := s.store.QueueImageFileRestore(r.Context(), id, formID(r, "agent_id"), part, paths, target)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "restore.files", "run #%d from backup #%d, %d paths to %q", rid, id, len(paths), target)
	redirectMsg(w, r, fmt.Sprintf("/runs/%d", rid), "File restore queued.")
}

// QueueImageFileRestore creates a run that extracts paths from partition
// part of an image backup on the given agent.
func (s *Store) QueueImageFileRestore(ctx context.Context, backupRunID, agentID int64, part int, paths []string, target string) (int64, error) {
	b, err := s.GetRun(ctx, backupRunID)
	if err != nil {
		return 0, err
	}
	if b.Kind != api.KindImageBackup || b.SnapshotID == "" {
		return 0, errors.New("run has no disk image")
	}
	if _, err := s.GetAgent(ctx, agentID); err != nil {
		return 0, errors.New("unknown agent")
	}
	clean := make([]string, len(paths))
	for i, p := range paths {
		clean[i] = imaging.CleanPath(p)
	}
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, snapshot_id, paths, restore_target, image_partitions)
		VALUES($1,$2,'image-file-restore','manual',$3,$4,$5,$6,$7,$8) RETURNING id`,
		agentID, b.JobID, b.RepoURL, b.TargetID, b.SnapshotID, clean, target, []int{part}).Scan(&id)
	return id, err
}
