package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// FreeUnusedSpace deletes, in the repositories of an agent, the data no
// backup uses (Unirea fork, 1 December 2026). Space is otherwise freed only
// when retention removes old backups, so what a failed first backup
// uploaded stayed there for as long as the firm had no backup to remove.
// The backups themselves are not touched. With dryRun it only counts; with
// repack, packs partly used are rewritten too (slower: their used data is
// downloaded and uploaded again). It holds the repository's exclusive lock,
// so it waits for no backup and fails if one is running.
func FreeUnusedSpace(ctx context.Context, store *Store, agentID int64, dryRun, repack bool, say func(string)) error {
	repos, err := store.agentRepos(ctx, agentID)
	if err != nil {
		return err
	}
	if len(repos) == 0 {
		return errors.New("the agent has no backups on storage the console can reach")
	}
	// One storage that does not answer must not keep the others full.
	var failed []error
	for _, x := range repos {
		if x.Local() {
			say(fmt.Sprintf("%s: skipped, on a disk of the agent's computer", x.URL))
			continue
		}
		t, err := store.GetTarget(ctx, x.TargetID)
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: storage target: %w", x.URL, err))
			continue
		}
		if t.SFTPKey != "" {
			say(fmt.Sprintf("%s: skipped, SSH key sign-in", x.URL))
			continue
		}
		be, err := backend.Open(ctx, x.URL, backend.Options{
			SFTPPassword: t.SFTPPassword, SFTPHostKey: t.SFTPHostKey,
			S3AccessKey: t.S3AccessKey, S3SecretKey: t.S3SecretKey, S3Region: t.S3Region, S3LockDays: t.S3LockDays,
			SMBPassword: t.SMBPassword, SMBDomain: t.SMBDomain,
			HardenedKey: t.HardenedKey, HardenedFingerprint: t.HardenedFingerprint,
			AzureKey: t.AzureKey, AzureSAS: t.AzureSAS,
		})
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", x.URL, err))
			continue
		}
		err = freeRepo(ctx, be, t.RecoveryKey, x.URL, dryRun, repack, say)
		be.Close()
		if err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

func freeRepo(ctx context.Context, be backend.Backend, key, url string, dryRun, repack bool, say func(string)) error {
	r, err := repo.Open(ctx, be, repo.Password(key))
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	defer r.Close() // after Unlock, which waits for the uploads of a rewrite that failed
	// Counting only reads; deleting must be alone with the repository.
	lock, err := r.Lock(ctx, !dryRun, 2*time.Minute)
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	defer lock.Unlock()
	start := time.Now()
	st, err := r.Prune(ctx, repo.PruneOptions{DryRun: dryRun, NoRepack: !repack, Progress: say})
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	verb := "freed"
	if dryRun {
		verb = "would free"
	}
	say(fmt.Sprintf("%s: %d backups, %d packs; %s %s (%d packs in no index, %s; %d packs deleted, %d rewritten); %s used data left; %d partly used packs kept with %s unused; %s",
		url, st.Snapshots, st.PacksTotal, verb, humanBytes(st.BytesFreed), st.PacksUnindexed, humanBytes(st.BytesUnindexed),
		st.PacksDeleted, st.PacksRepacked, humanBytes(st.BytesRemaining), st.PacksPartlyUsed, humanBytes(st.BytesUnusedKept),
		time.Since(start).Round(time.Second)))
	return nil
}
