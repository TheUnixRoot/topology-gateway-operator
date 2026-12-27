package load

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func stat(t *testing.T, root string, pid, parent, ticks, pages int) {
	t.Helper()
	dir := filepath.Join(root, fmt.Sprint(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s := fmt.Sprintf("%d (a) b (c) S %d 1 1 0 -1 0 0 0 0 0 %d 3 0 0 20 0 9 0 100 5000 %d 18446744073709551615 0\n", pid, parent, ticks-3, pages)
	tmp := filepath.Join(root, "tmp")
	if err := os.WriteFile(tmp, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "stat")); err != nil {
		t.Fatal(err)
	}
}

func TestUsageOfAProcessTree(t *testing.T) {
	root := t.TempDir()
	mib := (1 << 20) / os.Getpagesize()
	stat(t, root, 10, 1, 1000, 10*mib)
	stat(t, root, 11, 10, 500, 20*mib) // worker
	stat(t, root, 12, 11, 100, 5*mib)  // its child
	stat(t, root, 20, 1, 9999, 900*mib)
	m, err := watch(root, 10, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	stat(t, root, 10, 1, 1050, 10*mib)
	stat(t, root, 11, 10, 700, 40*mib)
	stat(t, root, 13, 10, 30, 5*mib) // began later
	if err := os.RemoveAll(filepath.Join(root, "12")); err != nil {
		t.Fatal(err)
	}
	u, err := m.Stop()
	if err != nil {
		t.Fatal(err)
	}
	if u.CPUSeconds != 2.8 || u.Processes != 3 || u.PeakRSSMiB != 55 || u.AvgRSSMiB != 45 || u.Seconds <= 0 || u.Cores() <= 0 {
		t.Errorf("usage = %+v", u)
	}
	if (Usage{}).Cores() != 0 {
		t.Error("cores without time")
	}
}

func TestTheTargetDies(t *testing.T) {
	root := t.TempDir()
	if _, err := watch(root, 10, time.Hour); err == nil {
		t.Error("a process that does not exist was measured")
	}
	stat(t, root, 10, 1, 1000, 1)
	m, err := watch(root, 10, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "10")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Stop(); err == nil {
		t.Error("the figures of a dead process were reported")
	}
}

func TestOwnUsage(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc")
	}
	m, err := Watch(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	x := 0
	for begin := time.Now(); time.Since(begin) < 300*time.Millisecond; x++ {
	}
	u, err := m.Stop()
	if err != nil || u.CPUSeconds < 0.05 || u.PeakRSSMiB < 1 || u.PeakRSSMiB < u.AvgRSSMiB {
		t.Errorf("%+v %v", u, err)
	}
}

func TestMalformedStat(t *testing.T) {
	for _, s := range []string{"", "1 (x", "1 (x) S 1 2 3", "1 (x) S a 1 1 0 -1 0 0 0 0 0 1 3 0 0 20 0 9 0 100 5000 7 0"} {
		if _, err := parseStat([]byte(s)); err == nil {
			t.Errorf("%q was accepted", s)
		}
	}
}
