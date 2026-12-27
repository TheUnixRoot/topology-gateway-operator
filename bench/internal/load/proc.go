package load

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Usage of a process and its descendants while requests were measured.
type Usage struct {
	Processes  int     `json:"processes"`
	CPUSeconds float64 `json:"cpuSeconds"`
	Seconds    float64 `json:"seconds"`
	AvgRSSMiB  float64 `json:"avgRSSMiB"`
	PeakRSSMiB float64 `json:"peakRSSMiB"` // highest reading, taken four times a second
}

// Cores is the average number of busy cores.
func (u Usage) Cores() float64 {
	if u.Seconds == 0 {
		return 0
	}
	return u.CPUSeconds / u.Seconds
}

const ticksPerSecond = 100 // USER_HZ, the same for every architecture that Go supports

// Monitor reads /proc while it runs. Servers with several workers are one target, so the whole process tree counts.
type Monitor struct {
	root   string
	pid    int
	start  time.Time
	ticks  map[int]int64 // of every process, at the first reading
	last   map[int]int64
	sum    float64
	peak   float64
	n      int
	procs  int
	stop   chan struct{}
	done   sync.WaitGroup
	broken error
}

// Watch starts to measure.
func Watch(pid int) (*Monitor, error) { return watch("/proc", pid, 250*time.Millisecond) }

func watch(root string, pid int, every time.Duration) (*Monitor, error) {
	m := &Monitor{root: root, pid: pid, start: time.Now(), stop: make(chan struct{})}
	if err := m.read(); err != nil {
		return nil, err
	}
	m.done.Go(func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-t.C:
				if err := m.read(); err != nil {
					m.broken = err
					return
				}
			}
		}
	})
	return m, nil
}

// Stop returns the usage since Watch. It is an error if the target died meanwhile.
func (m *Monitor) Stop() (Usage, error) {
	close(m.stop)
	m.done.Wait()
	if m.broken == nil {
		m.broken = m.read()
	}
	if m.broken != nil {
		return Usage{}, m.broken
	}
	total := int64(0)
	for pid, t := range m.last {
		total += t - m.ticks[pid] // a process that began later started at 0
	}
	return Usage{Processes: m.procs, CPUSeconds: float64(total) / ticksPerSecond, Seconds: time.Since(m.start).Seconds(), AvgRSSMiB: m.sum / float64(m.n), PeakRSSMiB: m.peak}, nil
}

type process struct {
	parent int
	ticks  int64
	pages  int64
}

func (m *Monitor) read() error {
	files, _ := filepath.Glob(m.root + "/[0-9]*/stat")
	all, children := map[int]process{}, map[int][]int{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue // it ended
		}
		pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(f)))
		if p, err := parseStat(raw); err == nil {
			all[pid] = p
			children[p.parent] = append(children[p.parent], pid)
		}
	}
	if _, ok := all[m.pid]; !ok {
		return fmt.Errorf("process %d not found in %s", m.pid, m.root)
	}
	if m.last == nil {
		m.last = map[int]int64{}
	}
	rss := int64(0)
	queue, seen := []int{m.pid}, map[int]bool{m.pid: true}
	for i := 0; i < len(queue); i++ {
		p := all[queue[i]]
		m.last[queue[i]] = p.ticks
		rss += p.pages
		for _, c := range children[queue[i]] {
			if !seen[c] {
				seen[c] = true
				queue = append(queue, c)
			}
		}
	}
	if m.ticks == nil {
		m.ticks = map[int]int64{}
		for pid, t := range m.last {
			m.ticks[pid] = t
		}
	}
	mib := float64(rss) * float64(os.Getpagesize()) / (1 << 20)
	m.sum, m.peak, m.n, m.procs = m.sum+mib, max(m.peak, mib), m.n+1, max(m.procs, len(queue))
	return nil
}

// parseStat reads /proc/<pid>/stat. The name of the command is in parentheses and may hold spaces and parentheses itself.
func parseStat(raw []byte) (process, error) {
	i := bytes.LastIndexByte(raw, ')')
	if i < 0 {
		return process{}, errors.New("malformed stat")
	}
	f := strings.Fields(string(raw[i+1:])) // from field 3 on
	if len(f) < 22 {
		return process{}, errors.New("malformed stat")
	}
	var n [4]int64
	for k, at := range []int{4 - 3, 14 - 3, 15 - 3, 24 - 3} { // ppid, utime, stime, rss
		v, err := strconv.ParseInt(f[at], 10, 64)
		if err != nil {
			return process{}, err
		}
		n[k] = v
	}
	return process{parent: int(n[0]), ticks: n[1] + n[2], pages: n[3]}, nil
}
