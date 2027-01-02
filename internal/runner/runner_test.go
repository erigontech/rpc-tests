package runner

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/erigontech/rpc-tests/internal/config"
	"github.com/erigontech/rpc-tests/internal/filter"
	"github.com/erigontech/rpc-tests/internal/testdata"
)

func TestStats_AddSuccess(t *testing.T) {
	s := &Stats{}
	metrics := testdata.TestMetrics{
		RoundTripTime:     100 * time.Millisecond,
		MarshallingTime:   10 * time.Millisecond,
		UnmarshallingTime: 20 * time.Millisecond,
		ComparisonCount:   1,
		EqualCount:        1,
	}

	s.AddSuccess(metrics)
	s.AddSuccess(metrics)

	if s.SuccessTests != 2 {
		t.Errorf("SuccessTests: got %d, want 2", s.SuccessTests)
	}
	if s.ExecutedTests != 2 {
		t.Errorf("ExecutedTests: got %d, want 2", s.ExecutedTests)
	}
	if s.TotalRoundTripTime != 200*time.Millisecond {
		t.Errorf("TotalRoundTripTime: got %v, want 200ms", s.TotalRoundTripTime)
	}
	if s.TotalComparisonCount != 2 {
		t.Errorf("TotalComparisonCount: got %d, want 2", s.TotalComparisonCount)
	}
	if s.TotalEqualCount != 2 {
		t.Errorf("TotalEqualCount: got %d, want 2", s.TotalEqualCount)
	}
}

func TestStats_AddFailure(t *testing.T) {
	s := &Stats{}
	s.AddFailure()
	s.AddFailure()

	if s.FailedTests != 2 {
		t.Errorf("FailedTests: got %d, want 2", s.FailedTests)
	}
	if s.ExecutedTests != 2 {
		t.Errorf("ExecutedTests: got %d, want 2", s.ExecutedTests)
	}
}

func TestIsStartTestReached(t *testing.T) {
	cfg := config.NewConfig()

	// No start test set
	if !IsStartTestReached(cfg, 1) {
		t.Error("should return true when no start test is set")
	}

	cfg.StartTest = "10"
	cfg.UpdateDirs()
	if IsStartTestReached(cfg, 5) {
		t.Error("test 5 should not be reached when start is 10")
	}
	if !IsStartTestReached(cfg, 10) {
		t.Error("test 10 should be reached when start is 10")
	}
	if !IsStartTestReached(cfg, 15) {
		t.Error("test 15 should be reached when start is 10")
	}
}

func TestShouldRunTest_NoFilters(t *testing.T) {
	cfg := config.NewConfig()
	if !ShouldRunTest(cfg, "test_01.json", 1) {
		t.Error("no filters should run all tests")
	}
}

func TestShouldRunTest_SpecificTestNumber(t *testing.T) {
	cfg := config.NewConfig()
	cfg.ReqTestNum = 5
	if ShouldRunTest(cfg, "test_01.json", 1) {
		t.Error("test 1 should not run when ReqTestNum=5")
	}
	if !ShouldRunTest(cfg, "test_01.json", 5) {
		t.Error("test 5 should run when ReqTestNum=5")
	}
}

func TestShouldRunTest_WithAPIPatternFilter(t *testing.T) {
	cfg := config.NewConfig()
	cfg.TestingAPIsWith = "eth_"
	// When TestingAPIsWith is set but no specific test number, should run
	if !ShouldRunTest(cfg, "test_01.json", 1) {
		t.Error("should run when API pattern matches and no test number filter")
	}
}

func TestShouldRunTest_WithExactAPIFilter(t *testing.T) {
	cfg := config.NewConfig()
	cfg.TestingAPIs = "eth_call"
	if !ShouldRunTest(cfg, "test_01.json", 1) {
		t.Error("should run when exact API matches and no test number filter")
	}
}

func TestCheckTestNameForNumber(t *testing.T) {
	tests := []struct {
		name string
		num  int
		want bool
	}{
		{"test_01.json", 1, true},
		{"test_01.json", 2, false},
		{"test_10.json", 10, true},
		{"test_10.json", 1, false},
		{"test_01.json", -1, true},
	}

	for _, tt := range tests {
		got := filter.CheckTestNameForNumber(tt.name, tt.num)
		if got != tt.want {
			t.Errorf("CheckTestNameForNumber(%q, %d): got %v, want %v", tt.name, tt.num, got, tt.want)
		}
	}
}

func TestMaxFailures_StopsAfterLimit(t *testing.T) {
	const maxFail = 3
	const totalTests = 10

	cfg := config.NewConfig()
	cfg.ExitOnFail = false
	cfg.MaxFailures = maxFail

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	stats := &Stats{}
	var entries []reportEntry
	var mu sync.Mutex

	ctxCancelled := false
	cancelWrapper := func() {
		ctxCancelled = true
	}

	for i := range totalTests {
		r := testdata.TestResult{
			Outcome: testdata.TestOutcome{Success: false, Error: fmt.Errorf("connection refused")},
			Test: &testdata.TestDescriptor{
				Name:          "eth_call/test_01.json",
				Number:        i + 1,
				TransportType: "http",
				Index:         i,
			},
		}
		printResult(w, &r, stats, cfg, cancelWrapper, &entries, &mu)
		if ctxCancelled {
			break
		}
	}
	w.Flush()

	if stats.FailedTests != maxFail {
		t.Errorf("FailedTests: got %d, want %d", stats.FailedTests, maxFail)
	}
	if !ctxCancelled {
		t.Error("cancelCtx should have been called when MaxFailures reached")
	}
	output := buf.String()
	if !strings.Contains(output, "ABORTED") {
		t.Errorf("expected ABORTED message in output, got:\n%s", output)
	}
	if !strings.Contains(output, fmt.Sprintf("%d", maxFail)) {
		t.Errorf("expected failure count %d in abort message, got:\n%s", maxFail, output)
	}
}

func TestMaxFailures_ZeroMeansUnlimited(t *testing.T) {
	const totalTests = 10

	cfg := config.NewConfig()
	cfg.ExitOnFail = false
	cfg.MaxFailures = 0 // unlimited

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	stats := &Stats{}
	var entries []reportEntry
	var mu sync.Mutex

	ctxCancelled := false
	cancelWrapper := func() {
		ctxCancelled = true
	}

	for i := range totalTests {
		r := testdata.TestResult{
			Outcome: testdata.TestOutcome{Success: false, Error: fmt.Errorf("connection refused")},
			Test: &testdata.TestDescriptor{
				Name:          "eth_call/test_01.json",
				Number:        i + 1,
				TransportType: "http",
				Index:         i,
			},
		}
		printResult(w, &r, stats, cfg, cancelWrapper, &entries, &mu)
	}
	w.Flush()

	if ctxCancelled {
		t.Error("cancelCtx should NOT be called when MaxFailures=0 (unlimited)")
	}
	if stats.FailedTests != totalTests {
		t.Errorf("FailedTests: got %d, want %d", stats.FailedTests, totalTests)
	}
}

// A latest-block failure prints the notes of the discarded attempts and the two heads, and
// carries both into the report entry.
func TestPrintResult_LatestHeadEvidence(t *testing.T) {
	cfg := config.NewConfig()
	cfg.ExitOnFail = false
	cfg.VerboseLevel = 1

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	stats := &Stats{}
	var entries []reportEntry
	var mu sync.Mutex

	r := testdata.TestResult{
		Outcome: testdata.TestOutcome{
			Success: false,
			Error:   fmt.Errorf("json diff mismatch"),
			Notes:   []string{"inconclusive attempt 1/3: head moved during test, retrying"},
			ErrorDetails: &testdata.ErrorDetails{
				Message: "json diff mismatch",
				Heads: &testdata.HeadEvidence{
					Before: []testdata.HeadSnapshot{
						{Target: "localhost:8545", Number: 100, Hash: "0xaa"},
						{Target: "localhost:8546", Number: 100, Hash: "0xaa"},
					},
					After: []testdata.HeadSnapshot{
						{Target: "localhost:8545", Number: 101, Hash: "0xbb"},
						{Target: "localhost:8546", Number: 100, Hash: "0xaa"},
					},
				},
			},
		},
		Test: &testdata.TestDescriptor{
			Name:          "debug_traceBlockByNumber/test_24.json",
			Number:        246,
			TransportType: "http",
			Latest:        true,
		},
	}
	printResult(w, &r, stats, cfg, func() {}, &entries, &mu)
	w.Flush()

	output := buf.String()
	for _, want := range []string{
		"inconclusive attempt 1/3",
		"heads before: localhost:8545=100/0xaa localhost:8546=100/0xaa",
		"heads after:  localhost:8545=101/0xbb localhost:8546=100/0xaa",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("expected %q in output, got:\n%s", want, output)
		}
	}
	if len(entries) != 1 {
		t.Fatalf("report entries: got %d, want 1", len(entries))
	}
	if len(entries[0].Notes) != 1 {
		t.Errorf("the report entry should carry the notes, got %+v", entries[0].Notes)
	}
	details, ok := entries[0].ErrorMessage.(*testdata.ErrorDetails)
	if !ok || details.Heads == nil {
		t.Errorf("the report entry should carry the head evidence, got %+v", entries[0].ErrorMessage)
	}
}

func TestPrintResult_OrderedOutput(t *testing.T) {
	const numTests = 50

	// Send results in reverse order to simulate out-of-order parallel completion
	resultsChan := make(chan testdata.TestResult, numTests)
	for i := numTests - 1; i >= 0; i-- {
		resultsChan <- testdata.TestResult{
			Outcome: testdata.TestOutcome{Success: true},
			Test: &testdata.TestDescriptor{
				Name:          "eth_call/test_01.json",
				Number:        i + 1,
				TransportType: "http",
				Index:         i,
			},
		}
	}
	close(resultsChan)

	// Run the collector logic
	cfg := config.NewConfig()
	cfg.VerboseLevel = 1
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	stats := &Stats{}
	pending := make(map[int]testdata.TestResult)
	nextIndex := 0

	for result := range resultsChan {
		pending[result.Test.Index] = result
		for {
			r, exists := pending[nextIndex]
			if !exists {
				break
			}
			delete(pending, nextIndex)
			nextIndex++
			var entries []reportEntry
			var mu sync.Mutex
			printResult(w, &r, stats, cfg, cancel, &entries, &mu)
		}
	}
	w.Flush()

	// Verify output is in order
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != numTests {
		t.Fatalf("expected %d lines, got %d", numTests, len(lines))
	}
	for i, line := range lines {
		expectedPrefix := fmt.Sprintf("%04d.", i+1)
		if !strings.HasPrefix(line, expectedPrefix) {
			t.Errorf("line %d: expected prefix %q, got %q", i, expectedPrefix, line[:min(len(line), 10)])
		}
	}
	if stats.SuccessTests != numTests {
		t.Errorf("SuccessTests: got %d, want %d", stats.SuccessTests, numTests)
	}
}

// A not comparable test is reported as such, also with --display-only-fail, without counting
// as passed or failed.
func TestPrintResult_NotComparable(t *testing.T) {
	cfg := config.NewConfig()
	cfg.ExitOnFail = true
	cfg.DisplayOnlyFail = true
	cfg.VerboseLevel = 1

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	stats := &Stats{}
	var entries []reportEntry
	var mu sync.Mutex

	r := testdata.TestResult{
		Outcome: testdata.TestOutcome{NotComparable: "reference limit"},
		Test:    &testdata.TestDescriptor{Name: "trace_call/test_01.json", Number: 1, TransportType: "http"},
	}
	printResult(w, &r, stats, cfg, func() { t.Error("the run must go on") }, &entries, &mu)
	w.Flush()

	if want := "not comparable: reference limit"; !strings.Contains(buf.String(), want) {
		t.Errorf("expected %q in output, got:\n%s", want, buf.String())
	}
	if stats.NotComparableTests != 1 || stats.ExecutedTests != 1 || stats.SuccessTests != 0 || stats.FailedTests != 0 {
		t.Errorf("stats: got %+v", stats)
	}
	if len(entries) != 1 || entries[0].Result != "NOT_COMPARABLE" || entries[0].ErrorMessage != "reference limit" {
		t.Errorf("report entries: got %+v", entries)
	}
}
