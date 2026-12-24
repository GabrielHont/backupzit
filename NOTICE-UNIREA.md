# Unirea Cloud changes

This fork of BackupZit remains licensed under the GNU Affero General Public
License, version 3 (AGPLv3). Original copyright and license notices are retained.

Changes made by Unirea Cloud, starting 7 November 2026:

- Parse console templates on first use to reduce idle memory; preserve all
  supported languages and documentation search.
- Add limited-use enrollment tokens, atomic agent limits and enrollment
  provenance, with public API endpoints and concurrency tests.
- Keep API audit labels separate from user identities used for approval.
- Share storage, job and file-restore mutations between the UI and public API,
  including encryption, audit, command permissions and four-eyes approvals.
- Extend the agent protocol with per-job Windows VSS and disk selections, and
  add yearly retention alongside the existing retention rules.
- Expose snapshot file listing, streaming file/ZIP downloads and agent
  restoration; add stable run cursors with filters applied before the limit.
- Add one-shot CLI API-token provisioning and initial password files, with
  token-only stdout and audit entries that exclude the token secret.
- Document all public routes in an embedded OpenAPI 3.1 contract and update
  the English API guide, with contract-to-route and response-shape tests.
- Negotiate extended job support explicitly through agent capabilities; escape
  S3 prefixes and display yearly-only retention safely in the console.
- Expose an authenticated agent installer catalog and allowlisted public
  downloads with real, cached SHA-256 checksums and safe directory resolution.
- Add persistent agent display names and API removal sharing UI approvals and
  audit, retaining backups and history even without registered repositories.
- Verify stable agent/run IDs and readable runs after job removal, and document
  unattended Windows MSI and Linux DEB/RPM installation with checksum checks.
- Offer the Corresponding Source of the running build (AGPLv3 section 13):
  a "Source code" link in the console footer and on signed-out pages, and
  `source_url` in `GET /api/v1/status`. Modified builds set it with
  `-ldflags "-X main.sourceURL=<repository>"`; the default is upstream.
- Faster backups: packs upload in the background, up to four at once, while
  reading and compression go on; blobs compress in parallel (up to four
  encoders), and Windows image backups store each partition's blocks with
  several workers behind a single front-to-back reader. Flush waits for the
  uploads before it, Close stops the rest, and a failed upload fails the run.
- Image backups and failing disks: a block the disk cannot read (media
  error) is read again in 4 KiB pieces; pieces that still fail are stored as
  zeros and reported, with the files that own them, as a warning instead of
  failing the whole copy (it stops past 64 MiB of them). The page, swap and
  hibernation files are left out of the image (the head of the hibernation
  file is stored as zeros, so a stale one is never resumed after a restore),
  free clusters inside used blocks are stored as zeros, and the progress
  total is the space really read, not the size of the disk.
- **Progress of running runs in the REST API** (30 November 2026):
  `GET /api/v1/runs` and `/runs/{id}` give running runs a `progress` object
  (bytes and files done, the total when known, the percentage, the speed over
  the last minutes and the seconds left), so the Unirea portal can show how
  far a copy is.
- **Freeing the space no backup uses** (1 December 2026): the console's
  `--free-unused-space <agent>` deletes, in that agent's repositories, the
  packs no backup uses, and with `--repack` rewrites those used only in part;
  `--dry-run` only counts. A read cut by the storage provider while
  repacking is retried up to 5 times.
- **Faster opening of large repositories** (1 December 2026): index files
  load 16 at a time instead of one by one, in listed order, so the first
  browse of a 600 GB image takes about a minute instead of several.
- **Downloads from disk images** (6 December 2026):
  `GET /api/v1/runs/{id}/image/download` streams one file of an image
  partition as it is, or several files and folders as one ZIP; what cannot
  be read is listed in the archive instead of stopping it.
  `GET /api/v1/runs/{id}/download` takes several `path` parameters too.
- **Faster image downloads** (6 December 2026): a volume the console opens
  reads ahead: while a file is read forward, up to 16 of its next 1 MiB
  blocks load from storage at once (64 for all volumes together), instead of
  one request at a time. Files already compressed go into the ZIP without
  deflating them again. A repository or volume in use is never closed under
  its reader by the browse cache; one dropped meanwhile closes when its last
  use ends.
- **Read-ahead by a file's own pieces** (7 December 2026): a file read
  from an image volume with read-ahead on loads the blocks of its next
  pieces, by its NTFS runs, so a file scattered over the disk is read ahead
  too; the window counts different blocks, and bytes past the initialized
  size are not loaded.
- **New backups open in the explorer after a pause** (24 December 2026): the
  console closes an idle repository together with its volumes, and loads the
  index again when a newer backup needs it (reading only); before, the first
  visit after a pause used the old index and the new backup did not open.
- **Backups that end well and hold what they say** (23 December 2026):
  - the page, swap and hibernation files are left out without a warning, in
    file backups too; Windows makes them again;
  - every new block is decoded again and compared before it is uploaded, with
    checksums up to the upload: a computer with faulty memory (RAM) no longer
    stores wrong data silently, and the run says that the memory must be tested;
  - all drives of a backup are snapshotted at the same moment (VSS snapshot
    set, with a fall back to one by one, reported), and a database or VM writer
    that failed to prepare its data is reported. **Written without a Windows
    computer to try it on;**
  - a run whose agent restarted no longer stays "running" for ever, which also
    kept every later backup of its job from starting; a result that arrives
    after a long loss of the connection is accepted;
  - an unreadable part of an older backup no longer fails the new ones: files,
    blocks and VM changes that relied on it are read again, and what could not
    be read is stored again instead of being counted as already there;
  - retention waits when the backup just made looks like ransomware or a mass
    deletion (`repo.Unusual`), instead of removing the last good one first;
  - another drive mounted in a folder, and folders a pattern such as
    `C:\Date\*\Acte` cannot look into, are reported instead of left out
    silently; more file types that programs keep open are read every time;
  - an MBR image fits the disk it came from, whose last partition may end where
    the disk ends; Hyper-V disks with 4096 byte sectors are created as such;
  - downloads: a repository stays open while a request reads from it; a VM
    archive lists what could not be read and is broken off when cut short;
  - no run is given to an agent that is replacing itself.
  Not covered: several nodes of a Hyper-V cluster making the first backup of a
  shared repository at the same moment; NTFS alternate data streams in file
  backups (disk images hold them); the LDM database of dynamic MBR disks.
