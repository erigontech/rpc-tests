package perf

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// userHZ is the unit of the CPU times in /proc/<pid>/stat: the kernel exports them in USER_HZ, fixed at 100 on Linux.
const userHZ = 100

const nodeSampleInterval = time.Second

// NodeInfo holds the resources the node process used during a test repetition, read from /proc.
// The RSS is the sum of anonymous memory (heap, stacks), resident pages of mapped files and shared memory;
// each max is taken on its own, so the max of the parts can be of different samples.
type NodeInfo struct {
	Process           string  `json:"process"`
	PID               int     `json:"pid"`
	Seconds           float64 `json:"seconds"`
	CPUSeconds        float64 `json:"cpuSeconds"`
	RSSStartBytes     uint64  `json:"rssStartBytes"`
	RSSEndBytes       uint64  `json:"rssEndBytes"`
	RSSMaxBytes       uint64  `json:"rssMaxBytes"`
	RSSAnonStartBytes uint64  `json:"rssAnonStartBytes"`
	RSSAnonEndBytes   uint64  `json:"rssAnonEndBytes"`
	RSSAnonMaxBytes   uint64  `json:"rssAnonMaxBytes"`
	RSSFileMaxBytes   uint64  `json:"rssFileMaxBytes"`
	RSSShmemMaxBytes  uint64  `json:"rssShmemMaxBytes"`
	WriteSyscalls     *uint64 `json:"writeSyscalls,omitempty"`
	SamplesFile       string  `json:"samplesFile"`
}

type procSample struct {
	at            time.Time
	cpuTicks      uint64
	rssBytes      uint64
	rssAnonBytes  uint64
	rssFileBytes  uint64
	rssShmemBytes uint64
	writeSyscalls uint64
	// hasIO is false when io cannot be read: it is readable only by the owner of the process.
	hasIO bool
}

// findPID returns the lowest pid whose comm is name: the process name as pgrep -x matches it.
func findPID(procDir, name string) (int, bool) {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return 0, false
	}
	found := 0
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || (found != 0 && pid >= found) {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(procDir, e.Name(), "comm"))
		if err == nil && strings.TrimSpace(string(comm)) == name {
			found = pid
		}
	}
	return found, found != 0
}

func readProcSample(procDir string, pid int) (procSample, error) {
	dir := filepath.Join(procDir, strconv.Itoa(pid))
	s := procSample{at: time.Now()}

	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return s, err
	}
	// The comm field can contain spaces and parentheses: the fields after it start at the last ')'.
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	if len(fields) < 13 {
		return s, fmt.Errorf("short %s/stat", dir)
	}
	utime, err1 := strconv.ParseUint(fields[11], 10, 64)
	stime, err2 := strconv.ParseUint(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		return s, fmt.Errorf("bad CPU times in %s/stat", dir)
	}
	s.cpuTicks = utime + stime

	rss, err := procFields(filepath.Join(dir, "status"), "VmRSS:", "RssAnon:", "RssFile:", "RssShmem:")
	if err != nil {
		return s, err
	}
	s.rssBytes, s.rssAnonBytes, s.rssFileBytes, s.rssShmemBytes = rss[0]*1024, rss[1]*1024, rss[2]*1024, rss[3]*1024

	if io, err := procFields(filepath.Join(dir, "io"), "syscw:"); err == nil {
		s.writeSyscalls, s.hasIO = io[0], true
	}
	return s, nil
}

// procFields returns the first number after each key in a "key value [unit]" /proc file, read once.
func procFields(path string, keys ...string) ([]uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	values := make(map[string]string)
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); len(fields) >= 2 {
			values[fields[0]] = fields[1]
		}
	}
	numbers := make([]uint64, len(keys))
	for i, key := range keys {
		value, ok := values[key]
		if !ok {
			return nil, fmt.Errorf("%s not found in %s", key, path)
		}
		if numbers[i], err = strconv.ParseUint(value, 10, 64); err != nil {
			return nil, fmt.Errorf("bad %s in %s: %w", key, path, err)
		}
	}
	return numbers, nil
}

func summarizeNode(process string, pid int, samples []procSample, samplesFile string) *NodeInfo {
	first, last := samples[0], samples[len(samples)-1]
	node := &NodeInfo{
		Process:           process,
		PID:               pid,
		Seconds:           last.at.Sub(first.at).Seconds(),
		CPUSeconds:        float64(last.cpuTicks-first.cpuTicks) / userHZ,
		RSSStartBytes:     first.rssBytes,
		RSSEndBytes:       last.rssBytes,
		RSSAnonStartBytes: first.rssAnonBytes,
		RSSAnonEndBytes:   last.rssAnonBytes,
		SamplesFile:       samplesFile,
	}
	if first.hasIO && last.hasIO {
		writeSyscalls := last.writeSyscalls - first.writeSyscalls
		node.WriteSyscalls = &writeSyscalls
	}
	for _, s := range samples {
		node.RSSMaxBytes = max(node.RSSMaxBytes, s.rssBytes)
		node.RSSAnonMaxBytes = max(node.RSSAnonMaxBytes, s.rssAnonBytes)
		node.RSSFileMaxBytes = max(node.RSSFileMaxBytes, s.rssFileBytes)
		node.RSSShmemMaxBytes = max(node.RSSShmemMaxBytes, s.rssShmemBytes)
	}
	return node
}

// nodeSampler reads /proc/<pid> every interval and writes each sample to a CSV series.
type nodeSampler struct {
	procDir, process string
	pid              int
	csvPath          string
	csv              *os.File
	samples          []procSample
	done             chan struct{}
	wg               sync.WaitGroup
	mu               sync.Mutex
}

func startNodeSampler(procDir, process string, pid int, interval time.Duration, csvPath string) (*nodeSampler, error) {
	first, err := readProcSample(procDir, pid)
	if err != nil {
		return nil, err
	}
	f, err := os.Create(csvPath)
	if err != nil {
		return nil, err
	}
	if _, err := f.WriteString("ms,cpuTicks,rssBytes,writeSyscalls,rssAnonBytes,rssFileBytes,rssShmemBytes\n"); err != nil {
		f.Close()
		return nil, err
	}
	s := &nodeSampler{procDir: procDir, process: process, pid: pid, csvPath: csvPath, csv: f, done: make(chan struct{})}
	s.add(first)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.done:
				return
			case <-ticker.C:
				if sample, err := readProcSample(procDir, pid); err == nil {
					s.add(sample)
				}
			}
		}
	}()
	return s, nil
}

func (s *nodeSampler) add(sample procSample) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.samples = append(s.samples, sample)
	writeSyscalls := ""
	if sample.hasIO {
		writeSyscalls = strconv.FormatUint(sample.writeSyscalls, 10)
	}
	fmt.Fprintf(s.csv, "%d,%d,%d,%s,%d,%d,%d\n", sample.at.UnixMilli(), sample.cpuTicks, sample.rssBytes, writeSyscalls,
		sample.rssAnonBytes, sample.rssFileBytes, sample.rssShmemBytes)
}

// stop takes the last sample and returns the summary of the repetition.
func (s *nodeSampler) stop() *NodeInfo {
	close(s.done)
	s.wg.Wait()
	if sample, err := readProcSample(s.procDir, s.pid); err == nil {
		s.add(sample)
	}
	s.csv.Close()
	return summarizeNode(s.process, s.pid, s.samples, filepath.Base(s.csvPath))
}

// startNodeSampler samples the node process next to the vegeta binary of the repetition; nil when it cannot be read.
func (pt *PerfTest) startNodeSampler() *nodeSampler {
	process := pt.Config.ProcessName()
	pid, ok := findPID(pt.procDir, process)
	if !ok {
		return nil
	}
	csvPath := strings.TrimSuffix(pt.Config.BinaryFileFullPathname, ".bin") + ".proc.csv"
	sampler, err := startNodeSampler(pt.procDir, process, pid, nodeSampleInterval, csvPath)
	if err != nil {
		return nil
	}
	return sampler
}

// formatNode is the console line of the node resources of a repetition.
func formatNode(node *NodeInfo) string {
	rssDeltaMiB := (int64(node.RSSEndBytes) - int64(node.RSSStartBytes)) >> 20
	line := fmt.Sprintf("      node cpu=%.1fs (%.1f%%) rss max=%.2fGiB (%+dMiB) anon max=%.2fGiB file max=%.2fGiB",
		node.CPUSeconds, 100*node.CPUSeconds/node.Seconds, float64(node.RSSMaxBytes)/(1<<30), rssDeltaMiB,
		float64(node.RSSAnonMaxBytes)/(1<<30), float64(node.RSSFileMaxBytes)/(1<<30))
	if node.WriteSyscalls != nil {
		line += fmt.Sprintf(" write syscalls=%d (%.0f/s)", *node.WriteSyscalls, float64(*node.WriteSyscalls)/node.Seconds)
	}
	return line
}
