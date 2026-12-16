package server

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/max-zit/backupzit/internal/imaging"
)

// Dynamic disks in the image explorer (Unirea fork, 16 December 2026). An
// image keeps a dynamic disk's "LDM data" partition whole, with no file
// system of its own, so its volume (a software mirror like ContAssist's E:)
// was never offered for browsing. The computer's disk list says which
// volume such a partition holds. Only a mirror is offered: each of its disks
// holds the whole volume in one piece, while a simple volume may be in
// several pieces that this reader would not put together. The volume is
// opened at the partition's start; if it is not there, opening fails with an
// error (it is not an NTFS boot sector), it never reads other data. A mirror
// is offered once, on the first of its disks that the image holds.

// hostedVolume is the volume a dynamic disk partition of an image holds.
type hostedVolume struct {
	MountPoints []string
	Label       string
}

// hostedVolumes maps the partition refs of run's dynamic disk partitions to
// the mirrored NTFS volume each holds, from the disk list of the run's computer.
func (s *Server) hostedVolumes(ctx context.Context, run Run) map[int]hostedVolume {
	out := map[int]hostedVolume{}
	a, err := s.store.GetAgent(ctx, run.AgentID)
	if err != nil {
		return out
	}
	type key struct{ disk, part int }
	known := map[key]imaging.HostedVolume{}
	for _, d := range a.Disks() {
		for _, p := range d.Partitions {
			if len(p.Volumes) != 1 {
				continue
			}
			v := p.Volumes[0]
			if strings.EqualFold(v.FileSystem, "NTFS") && v.Layout == "mirror" && distinct(v.Disks) && slices.Contains(v.Disks, d.Number) {
				known[key{d.Number, p.Number}] = v
			}
		}
	}
	offered := map[string]bool{}
	for _, d := range imageDetails(run) {
		for i := range d.Partitions {
			p := &d.Partitions[i]
			if !p.Included || p.FileSystem != "" || !imaging.IsLDMDataImage(p) {
				continue
			}
			v, ok := known[key{d.Number, p.Number}]
			if !ok {
				continue
			}
			id := fmt.Sprint(v.Disks, v.MountPoints, v.Label, v.Size)
			if offered[id] {
				continue
			}
			offered[id] = true
			out[imaging.PartRef(d.Index, p.Number)] = hostedVolume{MountPoints: v.MountPoints, Label: v.Label}
		}
	}
	return out
}

// distinct tells a list of disks without repeats: a mirror whose plex is in
// several pieces names its disk more than once.
func distinct(disks []int) bool {
	seen := map[int]bool{}
	for _, d := range disks {
		if seen[d] {
			return false
		}
		seen[d] = true
	}
	return len(disks) > 1
}

// browsableOrHosted accepts an NTFS partition of run, or the volume of one of
// its dynamic disk partitions.
func (s *Server) browsableOrHosted(ctx context.Context, run Run, ref int) error {
	err := browsablePart(run, ref)
	if err == nil {
		return nil
	}
	if _, ok := s.hostedVolumes(ctx, run)[ref]; ok {
		return nil
	}
	return err
}
