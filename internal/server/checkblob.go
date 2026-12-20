package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// CheckBlob looks into a damaged blob (Unirea fork, 20 December 2026), only
// reading: every pack that holds a blob whose ID starts with prefix is read
// again and verified, and the backups whose image uses it are listed, with
// the partition and the place in it. For one firm a repack stopped at
// "data blob fe935070: decryption failed".
func CheckBlob(ctx context.Context, store *Store, agentID int64, prefix string, say func(string)) error {
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	if len(prefix) < 6 {
		return errors.New("give at least 6 hex digits of the blob ID")
	}
	repos, err := store.agentRepos(ctx, agentID)
	if err != nil {
		return err
	}
	for _, x := range repos {
		if x.Local() {
			continue
		}
		t, err := store.GetTarget(ctx, x.TargetID)
		if err != nil {
			return fmt.Errorf("%s: storage target: %w", x.URL, err)
		}
		be, err := backend.Open(ctx, x.URL, backend.Options{
			SFTPPassword: t.SFTPPassword, SFTPHostKey: t.SFTPHostKey,
			S3AccessKey: t.S3AccessKey, S3SecretKey: t.S3SecretKey, S3Region: t.S3Region, S3LockDays: t.S3LockDays,
			SMBPassword: t.SMBPassword, SMBDomain: t.SMBDomain,
			HardenedKey: t.HardenedKey, HardenedFingerprint: t.HardenedFingerprint,
			AzureKey: t.AzureKey, AzureSAS: t.AzureSAS,
		})
		if err != nil {
			return fmt.Errorf("%s: %w", x.URL, err)
		}
		err = checkBlobIn(ctx, be, t.RecoveryKey, x.URL, prefix, say)
		be.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func checkBlobIn(ctx context.Context, be backend.Backend, key, url, prefix string, say func(string)) error {
	r, err := repo.Open(ctx, be, repo.Password(key))
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	var found []repo.BlobHandle
	packs := map[repo.ID]bool{}
	r.Index().Each(func(h repo.BlobHandle, l repo.Location) {
		if strings.HasPrefix(h.ID.String(), prefix) {
			found = append(found, h)
			packs[l.Pack] = true
		}
	})
	say(fmt.Sprintf("%s: %d indexed blobs start with %s, in %d packs", url, len(found), prefix, len(packs)))
	for p := range packs {
		n, err := r.VerifyPack(ctx, p)
		if err != nil {
			say(fmt.Sprintf("pack %s: DAMAGED: %v", p.Short(), err))
		} else {
			say(fmt.Sprintf("pack %s: read again, %d blobs verified, all fine", p.Short(), n))
		}
	}
	for _, h := range found {
		if _, err := r.LoadBlob(ctx, h.Type, h.ID); err != nil {
			say(fmt.Sprintf("blob %s: %v", h.ID.Short(), err))
		} else {
			say(fmt.Sprintf("blob %s: reads fine now", h.ID.Short()))
		}
	}
	sns, err := r.ListSnapshots(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	for _, sn := range sns {
		for di := range sn.Images {
			for pi := range sn.Images[di].Partitions {
				p := &sn.Images[di].Partitions[pi]
				if !p.Included || len(p.Maps) == 0 {
					continue
				}
				ids, err := r.LoadBlockMap(ctx, p)
				if err != nil {
					say(fmt.Sprintf("backup %s disk %d partition %d: block map: %v", sn.ID.Short(), di, p.Number, err))
					continue
				}
				var at []string
				for b, id := range ids {
					if strings.HasPrefix(id.String(), prefix) {
						at = append(at, fmt.Sprintf("block %d (byte %d)", b, uint64(b)*uint64(p.BlockSize)))
					}
				}
				if len(at) > 0 {
					say(fmt.Sprintf("backup %s of %s, disk %d partition %d %v: uses it at %s",
						sn.ID.Short(), sn.Time.Format("2006-01-02 15:04"), di, p.Number, p.MountPoints, strings.Join(at, ", ")))
				}
			}
		}
	}
	return nil
}
