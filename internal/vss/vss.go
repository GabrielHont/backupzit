// Package vss creates Volume Shadow Copy snapshots so backups read a
// consistent, point-in-time view of the volume, including files that other
// programs keep open or locked.
package vss

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Set is a group of snapshots, one per volume, that live for one backup.
type Set struct {
	snaps map[string]string // lower-case volume ("c:") -> snapshot device path
	close []func() error
}

// Map translates a path on a snapshotted volume into the same path inside
// the snapshot. Paths on other volumes are returned unchanged.
func (s *Set) Map(p string) string {
	if s == nil {
		return p
	}
	vol := filepath.VolumeName(p)
	dev, ok := s.snaps[strings.ToLower(vol)]
	if !ok {
		return p
	}
	return dev + p[len(vol):]
}

// Volumes returns the snapshotted volumes.
func (s *Set) Volumes() []string {
	if s == nil {
		return nil
	}
	var out []string
	for v := range s.snaps {
		out = append(out, strings.ToUpper(v))
	}
	return out
}

// Close deletes all snapshots of the set.
func (s *Set) Close() error {
	if s == nil {
		return nil
	}
	var first error
	for _, c := range s.close {
		if err := c(); err != nil && first == nil {
			first = err
		}
	}
	s.close = nil
	return first
}

// createMu serializes creating snapshots: Windows creates one snapshot set
// at a time, and an agent may run several backups at once.
var createMu sync.Mutex

// Replaced by tests.
var (
	takeOne = snapshotVolume
	takeSet = snapshotVolumes
	sizeOf  = volumeSize
)

// smallVolume: the start and recovery partitions often have no room for a
// shadow copy, and no program keeps a database on them.
const smallVolume = 2 << 30

// take snapshots volumes (each as Windows wants it, ending in a backslash)
// at the same moment, so a database on one drive and its log on another
// belong together (Unirea fork, 23 December 2026; before, each volume had its
// own snapshot, minutes apart). A volume that cannot join must not cost the
// others theirs: when the set fails, the small volumes are snapshotted on
// their own, and when that is not enough, every one is, as before. failed is
// called for each volume left without a snapshot.
func (s *Set) take(volumes []string, timeout time.Duration, onErr ErrorHandler, failed func(vol string, err error), done func(vol, dev string)) {
	single := func(vols []string) {
		for _, v := range vols {
			dev, closeFn, err := takeOne(v, timeout, onErr)
			if err != nil {
				failed(v, err)
				continue
			}
			done(v, dev)
			s.close = append(s.close, closeFn)
		}
	}
	together := func(vols []string) error {
		devs, closeFn, err := takeSet(vols, timeout, onErr)
		if err != nil {
			return err
		}
		s.close = append(s.close, closeFn)
		var left []string
		for _, v := range vols {
			if dev, ok := devs[v]; ok {
				done(v, dev)
			} else {
				left = append(left, v)
			}
		}
		single(left)
		return nil
	}
	if len(volumes) == 0 {
		return
	}
	err := together(volumes)
	if err == nil {
		return
	}
	var big, small []string
	for _, v := range volumes {
		if n := sizeOf(v); n > 0 && n < smallVolume {
			small = append(small, v)
		} else {
			big = append(big, v)
		}
	}
	if len(big) > 0 && len(small) > 0 {
		if err = together(big); err == nil {
			single(small)
			return
		}
	}
	if len(big) > 1 {
		onErr("vss", fmt.Errorf("the drives could not be copied at the same moment, only one after another; a database spread over several drives may not match its log: %w", err))
	}
	single(volumes)
}

// Create snapshots every local volume that contains one of paths. Volumes
// that cannot be snapshotted (network shares, FAT, missing privileges) are
// reported through onErr and backed up live.
func Create(paths []string, timeout time.Duration, onErr ErrorHandler) (*Set, error) {
	createMu.Lock()
	defer createMu.Unlock()
	s := &Set{snaps: map[string]string{}}
	seen := map[string]bool{}
	var vols []string
	for _, p := range paths {
		vol := strings.ToLower(filepath.VolumeName(p))
		if vol == "" || seen[vol] {
			continue
		}
		seen[vol] = true
		if len(vol) != 2 || vol[1] != ':' {
			onErr(p, fmt.Errorf("VSS is not available for %s (network or non-drive path); reading it without a snapshot", vol))
			continue
		}
		vols = append(vols, vol+`\`)
	}
	s.take(vols, timeout, onErr, func(v string, err error) {
		v = strings.TrimSuffix(v, `\`)
		onErr(v, fmt.Errorf("VSS snapshot of %s failed, reading files without a snapshot: %w", strings.ToUpper(v), err))
	}, func(v, dev string) { s.snaps[strings.TrimSuffix(v, `\`)] = dev })
	return s, nil
}

// CreateVolumes snapshots whole volumes given as volume GUID paths
// (`\\?\Volume{...}\`), as used for image backups. Volumes that cannot be
// snapshotted are reported through onErr.
func CreateVolumes(volumes []string, timeout time.Duration, onErr ErrorHandler) *Set {
	createMu.Lock()
	defer createMu.Unlock()
	s := &Set{snaps: map[string]string{}}
	seen := map[string]bool{}
	var vols []string
	for _, v := range volumes {
		if key := strings.ToLower(v); !seen[key] {
			seen[key] = true
			vols = append(vols, v)
		}
	}
	s.take(vols, timeout, onErr, onErr, func(v, dev string) { s.snaps[strings.ToLower(v)] = dev })
	return s
}

// Device returns the shadow copy device (e.g.
// `\\?\GLOBALROOT\Device\HarddiskVolumeShadowCopy3`) of a volume
// snapshotted with CreateVolumes.
func (s *Set) Device(volume string) (string, bool) {
	if s == nil {
		return "", false
	}
	d, ok := s.snaps[strings.ToLower(volume)]
	return d, ok
}

// holdsData tells the writers that keep databases or virtual machines from
// the many small ones of Windows, whose failures (a slow WMI, an index) say
// nothing about the copy.
func holdsData(writer string) bool {
	w := strings.ToLower(writer)
	for _, s := range []string{"sql", "oracle", "exchange", "hyper-v", "ntds", "firebird", "postgres", "registry"} {
		if strings.Contains(w, s) {
			return true
		}
	}
	return false
}
