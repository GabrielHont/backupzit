package vss

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestVolumesTogether(t *testing.T) {
	defer func() {
		takeOne, takeSet, sizeOf = snapshotVolume, snapshotVolumes, volumeSize
	}()
	full := errors.New("no room for the shadow copy")
	for _, c := range []struct {
		name       string
		refuse     func(vols []string) bool // the set fails
		without    string                   // not accepted into the set
		wantCalls  string
		wantWarned bool
	}{
		{"all at once", func([]string) bool { return false }, "", "set(C,D,R)", false},
		{"small one has no room", func(v []string) bool { return slices.Contains(v, "R") }, "", "set(C,D,R) set(C,D) one(R)", false},
		{"never together", func([]string) bool { return true }, "", "set(C,D,R) set(C,D) one(C) one(D) one(R)", true},
		{"one not accepted", func([]string) bool { return false }, "D", "set(C,D,R) one(D)", false},
	} {
		var calls []string
		closed := 0
		takeOne = func(v string, _ time.Duration, _ ErrorHandler) (string, func() error, error) {
			calls = append(calls, "one("+v+")")
			return "dev" + v, func() error { closed++; return nil }, nil
		}
		takeSet = func(v []string, _ time.Duration, _ ErrorHandler) (map[string]string, func() error, error) {
			calls = append(calls, "set("+strings.Join(v, ",")+")")
			if c.refuse(v) {
				return nil, nil, full
			}
			out := map[string]string{}
			for _, x := range v {
				if x != c.without {
					out[x] = "dev" + x
				}
			}
			return out, func() error { closed++; return nil }, nil
		}
		sizeOf = func(v string) uint64 {
			if v == "R" {
				return 500 << 20
			}
			return 400 << 30
		}
		warned := false
		s := CreateVolumes([]string{"C", "D", "R", "C"}, time.Minute, func(item string, err error) {
			warned = true
			if !errors.Is(err, full) {
				t.Errorf("%s: %s: %v", c.name, item, err)
			}
		})
		if got := strings.Join(calls, " "); got != c.wantCalls {
			t.Errorf("%s: %s, want %s", c.name, got, c.wantCalls)
		}
		if warned != c.wantWarned {
			t.Errorf("%s: warned %v", c.name, warned)
		}
		for _, v := range []string{"C", "D", "R"} {
			if d, ok := s.Device(v); !ok || d != "dev"+v {
				t.Errorf("%s: %s has %q", c.name, v, d)
			}
		}
		want := len(s.close)
		if err := s.Close(); err != nil || closed != want || want == 0 {
			t.Errorf("%s: %d of %d closed, %v", c.name, closed, want, err)
		}
	}

	// Paths of a file backup, and a drive without any snapshot.
	takeSet = func([]string, time.Duration, ErrorHandler) (map[string]string, func() error, error) {
		return nil, nil, full
	}
	takeOne = func(v string, _ time.Duration, _ ErrorHandler) (string, func() error, error) {
		return "", nil, fmt.Errorf("%s: %w", v, full)
	}
	n := 0
	s := CreateVolumes([]string{"C"}, time.Minute, func(string, error) { n++ })
	if _, ok := s.Device("C"); ok || n != 1 {
		t.Errorf("a failed snapshot: %d messages", n)
	}
}

func TestHoldsData(t *testing.T) {
	for w, want := range map[string]bool{"SqlServerWriter": true, "Microsoft Hyper-V VSS Writer": true, "Registry Writer": true, "WMI Writer": false, "MSSearch Service Writer": false} {
		if holdsData(w) != want {
			t.Errorf("%s: %v", w, !want)
		}
	}
}
