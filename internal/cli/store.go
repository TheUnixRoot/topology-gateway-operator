package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	storeVersion = 1
	maxFile      = 4 << 20
	lockWait     = 45 * time.Second // longer than one refresh of another process
)

// session is what one gateway needs to get new tokens without a login.
type session struct {
	Issuer        string `json:"issuer"`
	ClientID      string `json:"clientID"`
	Audience      string `json:"audience"`
	AudienceParam string `json:"audienceParam"`
	TokenEndpoint string `json:"tokenEndpoint"`
	InsecureHTTP  bool   `json:"insecureHTTP,omitempty"`
	Token         string `json:"token"` // the one the gateway accepts
	RefreshToken  string `json:"refreshToken,omitempty"`
}

type sessions struct {
	Version  int                 `json:"version"`
	Last     string              `json:"last"` // gateway of the last login
	Gateways map[string]*session `json:"gateways"`
}

// store is the session file. Reading needs no lock, because writes replace the file; read-modify-write does.
type store struct {
	dir  string
	warn func(format string, args ...any)
}

func (a *app) store() (*store, error) {
	dir, own := os.Getenv("TOPOLOGY_CONFIG_DIR"), false
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return nil, fmt.Errorf("no configuration directory: %w (TOPOLOGY_CONFIG_DIR sets one)", err)
		}
		dir, own = filepath.Join(base, "topology"), true
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if tooOpen(info) {
		if !own { // it may be /tmp: not ours to change
			return nil, fmt.Errorf("%s is open to other users: run chmod 700 on it, or set TOPOLOGY_CONFIG_DIR to a directory that does not exist yet", dir)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, err
		}
	}
	return &store{dir: dir, warn: a.say}, nil
}

// tooOpen is about POSIX modes. On Windows the profile directory has an ACL for its user, and modes say nothing.
func tooOpen(i fs.FileInfo) bool { return runtime.GOOS != "windows" && i.Mode().Perm()&0o077 != 0 }

func (s *store) path() string { return filepath.Join(s.dir, "sessions.json") }

var errCorrupt = errors.New("the session file is damaged")

func (s *store) load() (*sessions, error) {
	empty := &sessions{Version: storeVersion, Gateways: map[string]*session{}}
	info, err := os.Lstat(s.path())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return empty, nil
	case err != nil:
		return nil, err
	case !info.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a regular file", s.path())
	case tooOpen(info):
		if err := os.Chmod(s.path(), 0o600); err != nil {
			return nil, fmt.Errorf("the session file is open to other users: %w", err)
		}
		s.warn("warning: %s was open to other users and is 0600 again. If somebody else uses this computer, log in again.", s.path())
	}
	raw, err := readFile(s.path())
	if err != nil {
		return nil, err
	}
	all := &sessions{}
	if err := json.Unmarshal(raw, all); err != nil {
		return nil, errCorrupt // without the parser's message, which may quote a token
	}
	if all.Version > storeVersion {
		return nil, fmt.Errorf("%s was written by a newer version of topology", s.path())
	}
	if all.Gateways == nil {
		all.Gateways = map[string]*session{}
	}
	for g, x := range all.Gateways {
		if x == nil {
			delete(all.Gateways, g)
		}
	}
	return all, nil
}

func (s *store) save(all *sessions) error {
	raw, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	if info, err := os.Lstat(s.path()); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", s.path())
	}
	return writeAtomic(s.path(), append(raw, '\n'), 0o600)
}

// update changes the file under the lock. A damaged file is replaced, or nobody could log in again.
func (s *store) update(ctx context.Context, change func(*sessions)) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	all, err := s.load()
	if errors.Is(err, errCorrupt) {
		s.warn("warning: %v and is replaced", err)
		all, err = &sessions{Version: storeVersion, Gateways: map[string]*session{}}, nil
	}
	if err != nil {
		return err
	}
	change(all)
	return s.save(all)
}

// lock keeps other processes from using the same refresh token. It is a lock of the operating system on an open file, which ends
// with its process: there are no stale locks, and the file itself means nothing and stays.
func (s *store) lock(ctx context.Context) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, lockWait)
	defer cancel()
	path := filepath.Join(s.dir, "lock")
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	for wait := 5 * time.Millisecond; ; wait = min(2*wait, 100*time.Millisecond) {
		unlock, err := tryLock(path)
		if err == nil {
			return unlock, nil
		}
		if !errors.Is(err, errBusy) {
			return nil, fmt.Errorf("cannot lock %s: %w", path, err)
		}
		if sleep(ctx, wait) != nil {
			return nil, fmt.Errorf("another topology process holds %s", path)
		}
	}
}

var errBusy = errors.New("locked")

// pick names the gateway of a command: the flag, the environment, or the last login.
func (s *sessions) pick(flagValue string) (string, error) {
	if g := cmp.Or(flagValue, os.Getenv("TOPOLOGY_GATEWAY")); g != "" {
		return gatewayURL(g, true) // login decides about http
	}
	if s.Last != "" && s.Gateways[s.Last] != nil {
		return s.Last, nil
	}
	names := make([]string, 0, len(s.Gateways))
	for g := range s.Gateways {
		names = append(names, g)
	}
	switch len(names) {
	case 0:
		return "", fmt.Errorf("%w: run 'topology login --gateway <url>'", errLogin)
	case 1:
		return names[0], nil
	}
	slices.Sort(names)
	return "", fmt.Errorf("choose a gateway with --gateway: %s", clean(strings.Join(names, ", "), 1000))
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err == nil && len(raw) > maxFile {
		err = fmt.Errorf("%s is too large", path)
	}
	return raw, err
}

// writeAtomic replaces a file, or leaves it as it was. The rename does not follow a symbolic link at path.
func writeAtomic(path string, data []byte, mode fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*") // 0600
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil && runtime.GOOS != "windows" {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
		for i := 0; err != nil && runtime.GOOS == "windows" && i < 20; i++ { // a reader has the file open
			time.Sleep(25 * time.Millisecond)
			err = os.Rename(f.Name(), path)
		}
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}
