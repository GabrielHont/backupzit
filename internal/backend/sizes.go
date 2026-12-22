package backend

import (
	"context"
	"os"
	"strings"

	"github.com/minio/minio-go/v7"
)

// sizeLister is storage whose listing gives the sizes too (Unirea fork).
type sizeLister interface {
	listSizes(ctx context.Context, dir string) (map[string]int64, error)
}

// ListSizes returns the names below dir with their sizes; -1 when the storage
// would have to be asked for each of them.
func ListSizes(ctx context.Context, b Backend, dir string) (map[string]int64, error) {
	inner := b
	switch t := b.(type) {
	case *throttled:
		inner = t.Backend
	case *throttledRetainer:
		inner = t.Backend
	}
	if l, ok := inner.(sizeLister); ok {
		return l.listSizes(ctx, dir)
	}
	names, err := b.List(ctx, dir)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(names))
	for _, n := range names {
		out[n] = -1
	}
	return out, nil
}

func (s *S3) listSizes(ctx context.Context, dir string) (map[string]int64, error) {
	out := map[string]int64{}
	if s.versions != nil { // an earlier state of the bucket: names only
		names, err := s.List(ctx, dir)
		for _, n := range names {
			out[n] = -1
		}
		return out, err
	}
	prefix := s.key(dir) + "/"
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if obj.Err != nil {
			return nil, withClockHint(obj.Err)
		}
		k := obj.Key
		if s.prefix != "" {
			k = strings.TrimPrefix(k, s.prefix+"/")
		}
		out[k] = obj.Size
	}
	return out, nil
}

func (l *Local) listSizes(ctx context.Context, dir string) (map[string]int64, error) {
	names, err := l.List(ctx, dir)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(names))
	for _, n := range names {
		fi, err := os.Stat(l.path(n))
		if err != nil {
			return nil, err
		}
		out[n] = fi.Size()
	}
	return out, nil
}
