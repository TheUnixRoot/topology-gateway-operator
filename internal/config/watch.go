package config

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Watch calls changed once at the start, for whatever happened between the first load and the first look, and then every time the
// content of the file or of the secrets directory differs from the last call. It polls, because
// kubelet publishes ConfigMaps and Secrets by swapping symlinks and inotify misses that on some file systems.
func Watch(ctx context.Context, path, secretsDir string, every time.Duration, changed func()) {
	last := fingerprint(path, secretsDir)
	changed()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if f := fingerprint(path, secretsDir); f != last {
				last = f
				changed()
			}
		}
	}
}

func fingerprint(path, secretsDir string) [32]byte {
	h := sha256.New()
	add := func(name string) {
		b, err := os.ReadFile(name)
		sum := sha256.Sum256(b)
		h.Write([]byte(name))
		h.Write(sum[:])
		if err != nil {
			h.Write([]byte("!"))
		}
	}
	add(path)
	if secretsDir != "" {
		es, _ := os.ReadDir(secretsDir)
		names := make([]string, 0, len(es))
		for _, e := range es {
			if n := e.Name(); n[0] != '.' { // "..data" and the timestamped directories behind it
				names = append(names, n)
			}
		}
		sort.Strings(names)
		for _, n := range names {
			add(filepath.Join(secretsDir, n))
		}
	}
	return [32]byte(h.Sum(nil))
}
