package perf

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// writeFakeProc writes the /proc files of pid under procDir: comm, stat with utime+stime = cpuTicks, VmRSS and syscw.
// Half of the RSS is anonymous, a quarter mapped files and a quarter shared memory.
func writeFakeProc(t *testing.T, procDir string, pid int, comm string, cpuTicks, rssKB, syscw uint64) {
	t.Helper()
	dir := filepath.Join(procDir, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Fields 14 and 15 of stat are utime and stime; the comm in parentheses may contain spaces.
	stat := strconv.Itoa(pid) + " (" + comm + ") S 1 2 3 4 5 6 7 8 9 10 " +
		strconv.FormatUint(cpuTicks-1, 10) + " 1 0 0 20 0 30 0 100\n"
	files := map[string]string{
		"comm": comm + "\n",
		"stat": stat,
		"status": "Name:\t" + comm + "\nVmPeak:\t 9999 kB\nVmRSS:\t " + strconv.FormatUint(rssKB, 10) +
			" kB\nRssAnon:\t " + strconv.FormatUint(rssKB/2, 10) + " kB\nRssFile:\t " + strconv.FormatUint(rssKB/4, 10) +
			" kB\nRssShmem:\t " + strconv.FormatUint(rssKB/4, 10) + " kB\nThreads:\t30\n",
		"io": "rchar: 1\nwchar: 2\nsyscr: 3\nsyscw: " + strconv.FormatUint(syscw, 10) + "\nread_bytes: 0\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadProcSample(t *testing.T) {
	procDir := t.TempDir()
	writeFakeProc(t, procDir, 42, "my node", 250, 1024, 77)

	s, err := readProcSample(procDir, 42)
	if err != nil {
		t.Fatalf("readProcSample: %v", err)
	}
	if s.cpuTicks != 250 {
		t.Errorf("cpuTicks = %d, want utime+stime = 250", s.cpuTicks)
	}
	if s.rssBytes != 1024*1024 {
		t.Errorf("rssBytes = %d, want %d", s.rssBytes, 1024*1024)
	}
	if s.rssAnonBytes != 512*1024 || s.rssFileBytes != 256*1024 || s.rssShmemBytes != 256*1024 {
		t.Errorf("anon, file, shmem = %d, %d, %d, want 512, 256 and 256 KiB", s.rssAnonBytes, s.rssFileBytes, s.rssShmemBytes)
	}
	if s.writeSyscalls != 77 {
		t.Errorf("writeSyscalls = %d, want 77", s.writeSyscalls)
	}
}

func TestReadProcSampleOfAMissingProcess(t *testing.T) {
	if _, err := readProcSample(t.TempDir(), 42); err == nil {
		t.Error("want an error when the process is not there")
	}
}

func uint64Ptr(n uint64) *uint64 { return &n }

// removeIO drops the io file of pid, as /proc shows it to another user than the owner of the process.
func removeIO(t *testing.T, procDir string, pid int) {
	t.Helper()
	if err := os.Remove(filepath.Join(procDir, strconv.Itoa(pid), "io")); err != nil {
		t.Fatal(err)
	}
}

func TestReadProcSampleWithoutIOKeepsCPUAndRSS(t *testing.T) {
	procDir := t.TempDir()
	writeFakeProc(t, procDir, 42, "reth", 250, 1024, 77)
	removeIO(t, procDir, 42)

	s, err := readProcSample(procDir, 42)
	if err != nil {
		t.Fatalf("readProcSample: %v, want a sample without the write syscalls", err)
	}
	if s.cpuTicks != 250 || s.rssBytes != 1024*1024 {
		t.Errorf("sample = %+v, want 250 CPU ticks and 1 MiB RSS", s)
	}
}

func TestNodeSamplerWithoutIOReportsCPUAndRSSOnly(t *testing.T) {
	procDir := t.TempDir()
	writeFakeProc(t, procDir, 42, "reth", 1000, 2048, 10)
	removeIO(t, procDir, 42)
	csvPath := filepath.Join(t.TempDir(), "run.proc.csv")

	sampler, err := startNodeSampler(procDir, "reth", 42, time.Hour, csvPath)
	if err != nil {
		t.Fatalf("startNodeSampler: %v, want a sampler without the write syscalls", err)
	}
	writeFakeProc(t, procDir, 42, "reth", 1200, 4096, 25)
	removeIO(t, procDir, 42)
	node := sampler.stop()

	if node.CPUSeconds != 2 || node.RSSMaxBytes != 4096*1024 {
		t.Errorf("node = %+v, want 2 CPU seconds and 4 MiB max RSS", *node)
	}
	data, err := json.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "writeSyscalls") {
		t.Errorf("node = %s, want no writeSyscalls when io cannot be read", data)
	}
	if line := formatNode(node); strings.Contains(line, "write syscalls") {
		t.Errorf("formatNode = %q, want no write syscalls when io cannot be read", line)
	}
	series, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(series)), "\n")
	if !strings.HasSuffix(lines[len(lines)-1], ",1200,4194304,,2097152,1048576,1048576") {
		t.Errorf("last sample = %q, want an empty writeSyscalls", lines[len(lines)-1])
	}
}

func TestFindPIDTakesTheOldestProcessWithThatName(t *testing.T) {
	procDir := t.TempDir()
	writeFakeProc(t, procDir, 900, "erigon", 1, 1, 1)
	writeFakeProc(t, procDir, 120, "erigon", 1, 1, 1)
	writeFakeProc(t, procDir, 50, "rpcdaemon", 1, 1, 1)
	if err := os.MkdirAll(filepath.Join(procDir, "self"), 0o755); err != nil {
		t.Fatal(err)
	}

	if pid, ok := findPID(procDir, "erigon"); !ok || pid != 120 {
		t.Errorf("findPID = %d, %v; want 120, true", pid, ok)
	}
	if _, ok := findPID(procDir, "geth"); ok {
		t.Error("findPID found a process that does not run")
	}
}

func TestSummarizeNodeSamples(t *testing.T) {
	start := time.Unix(1000, 0)
	samples := []procSample{
		{at: start, cpuTicks: 1000, rssBytes: 500, rssAnonBytes: 300, rssFileBytes: 200, writeSyscalls: 10, hasIO: true},
		{at: start.Add(time.Second), cpuTicks: 1100, rssBytes: 900, rssAnonBytes: 350, rssFileBytes: 540, rssShmemBytes: 10, writeSyscalls: 40, hasIO: true},
		{at: start.Add(2 * time.Second), cpuTicks: 1150, rssBytes: 700, rssAnonBytes: 400, rssFileBytes: 295, rssShmemBytes: 5, writeSyscalls: 70, hasIO: true},
	}

	node := summarizeNode("erigon", 7, samples, "x.proc.csv")

	want := NodeInfo{
		Process:           "erigon",
		PID:               7,
		Seconds:           2,
		CPUSeconds:        1.5,
		RSSStartBytes:     500,
		RSSEndBytes:       700,
		RSSMaxBytes:       900,
		RSSAnonStartBytes: 300,
		RSSAnonEndBytes:   400,
		RSSAnonMaxBytes:   400,
		RSSFileMaxBytes:   540,
		RSSShmemMaxBytes:  10,
		WriteSyscalls:     uint64Ptr(60),
		SamplesFile:       "x.proc.csv",
	}
	if !reflect.DeepEqual(*node, want) {
		t.Errorf("summarizeNode = %+v, want %+v", *node, want)
	}
}

func TestNodeSamplerWritesTheSeriesAndTheSummary(t *testing.T) {
	procDir := t.TempDir()
	writeFakeProc(t, procDir, 42, "erigon", 1000, 2048, 10)
	csvPath := filepath.Join(t.TempDir(), "run.proc.csv")

	sampler, err := startNodeSampler(procDir, "erigon", 42, time.Hour, csvPath)
	if err != nil {
		t.Fatalf("startNodeSampler: %v", err)
	}
	writeFakeProc(t, procDir, 42, "erigon", 1200, 4096, 25)
	node := sampler.stop()

	if node.CPUSeconds != 2 || node.WriteSyscalls == nil || *node.WriteSyscalls != 15 || node.RSSMaxBytes != 4096*1024 {
		t.Errorf("node = %+v, want 2 CPU seconds, 15 write syscalls, 4 MiB max RSS", *node)
	}
	if node.SamplesFile != "run.proc.csv" {
		t.Errorf("samplesFile = %q, want the base name of the series", node.SamplesFile)
	}
	data, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 || lines[0] != "ms,cpuTicks,rssBytes,writeSyscalls,rssAnonBytes,rssFileBytes,rssShmemBytes" {
		t.Fatalf("series = %q, want a header and the first and last sample", lines)
	}
	if !strings.HasSuffix(lines[2], ",1200,4194304,25,2097152,1048576,1048576") {
		t.Errorf("last sample = %q", lines[2])
	}
}

func TestNodeSamplerOfAMissingProcess(t *testing.T) {
	if _, err := startNodeSampler(t.TempDir(), "erigon", 42, time.Hour, filepath.Join(t.TempDir(), "x.proc.csv")); err == nil {
		t.Error("want an error when the process cannot be read")
	}
}

func TestFormatNode(t *testing.T) {
	node := &NodeInfo{Seconds: 2, CPUSeconds: 1.5, RSSStartBytes: 3 << 30, RSSEndBytes: 3<<30 - 5<<20, RSSMaxBytes: 7 << 29, RSSAnonMaxBytes: 5 << 28, RSSFileMaxBytes: 9 << 28, WriteSyscalls: uint64Ptr(2001)}

	want := "      node cpu=1.5s (75.0%) rss max=3.50GiB (-5MiB) anon max=1.25GiB file max=2.25GiB write syscalls=2001 (1000/s)"
	if got := formatNode(node); got != want {
		t.Errorf("formatNode =\n%q, want\n%q", got, want)
	}

	node.RSSEndBytes = 3<<30 + 137<<20
	if got := formatNode(node); !strings.Contains(got, "(+137MiB)") {
		t.Errorf("formatNode = %q, want the RSS growth signed (+137MiB)", got)
	}
}
