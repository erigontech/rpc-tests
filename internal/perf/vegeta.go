package perf

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	vegeta "github.com/tsenart/vegeta/v12/lib"
)

// VegetaTarget represents a single HTTP request target for Vegeta.
type VegetaTarget struct {
	Method string              `json:"method"`
	URL    string              `json:"url"`
	Body   []byte              `json:"body,omitempty"`
	Header map[string][]string `json:"header,omitempty"`
}

// PerfTest manages performance test execution.
type PerfTest struct {
	Config  *Config
	Report  *TestReport
	RunDirs *RunDirs
	procDir string
}

// NewPerfTest creates a new performance test instance.
func NewPerfTest(config *Config, report *TestReport, dirs *RunDirs) (*PerfTest, error) {
	pt := &PerfTest{
		Config:  config,
		Report:  report,
		RunDirs: dirs,
		procDir: "/proc",
	}

	if err := pt.Cleanup(true); err != nil {
		return nil, fmt.Errorf("initial cleanup failed: %w", err)
	}

	if err := pt.CopyAndExtractPatternFile(); err != nil {
		return nil, fmt.Errorf("failed to setup pattern file: %w", err)
	}

	return pt, nil
}

// Cleanup removes temporary files.
func (pt *PerfTest) Cleanup(initial bool) error {
	filesToRemove := []string{
		pt.RunDirs.TarFileName,
		"perf.data.old",
		"perf.data",
	}

	for _, fileName := range filesToRemove {
		_, err := os.Stat(fileName)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := os.Remove(fileName); err != nil {
			return err
		}
	}

	if err := os.RemoveAll(pt.RunDirs.PatternDir); err != nil {
		return err
	}

	// Without a test report nothing reads the run directory (the vegeta binary files) after the run.
	if initial || !pt.Config.CreateTestReport {
		if err := os.RemoveAll(pt.RunDirs.RunTestDir); err != nil {
			return err
		}
	} else {
		_ = os.Remove(pt.RunDirs.RunTestDir)
	}

	return nil
}

// isJSONL reports whether the pattern file holds one JSON-RPC request per line instead of a vegeta tar.
func (pt *PerfTest) isJSONL() bool {
	return strings.HasSuffix(pt.Config.VegetaPatternTarFile, ".jsonl")
}

// isSubscription reports whether the pattern holds eth_subscribe requests, run over WebSocket connections.
func (pt *PerfTest) isSubscription() bool {
	if !pt.isJSONL() {
		return false
	}
	method, err := JSONLTestType(pt.Config.VegetaPatternTarFile)
	return err == nil && method == "eth_subscribe"
}

// patternFile returns the file the targets are read from.
func (pt *PerfTest) patternFile() string {
	if pt.isJSONL() {
		return pt.Config.VegetaPatternTarFile
	}
	return pt.RunDirs.PatternBase + pt.Config.TestType + ".txt"
}

// jsonlURL returns the URL the requests of a JSONL pattern are posted to: the client address, on port
// 8545 unless it has one, as the vegeta targets of the tar patterns.
func (pt *PerfTest) jsonlURL() string {
	return NodeURL(pt.Config.ClientAddress)
}

// NodeURL returns the URL of the node at a client address, host or host:port, on port 8545 unless it has one.
func NodeURL(address string) string {
	if _, _, err := net.SplitHostPort(address); err != nil {
		address = net.JoinHostPort(address, "8545")
	}
	return "http://" + address
}

// CopyAndExtractPatternFile copies and extracts the vegeta pattern tar file; a JSONL pattern is read in place.
func (pt *PerfTest) CopyAndExtractPatternFile() error {
	if _, err := os.Stat(pt.Config.VegetaPatternTarFile); os.IsNotExist(err) {
		return fmt.Errorf("invalid pattern file: %s", pt.Config.VegetaPatternTarFile)
	}
	if pt.isJSONL() {
		return nil
	}

	if err := os.MkdirAll(pt.RunDirs.RunTestDir, 0755); err != nil {
		return fmt.Errorf("failed to create temp directory: %w", err)
	}

	if err := copyFile(pt.Config.VegetaPatternTarFile, pt.RunDirs.TarFileName); err != nil {
		return fmt.Errorf("failed to copy pattern file: %w", err)
	}

	if pt.Config.Tracing {
		fmt.Printf("Copy Vegeta pattern: %s -> %s\n", pt.Config.VegetaPatternTarFile, pt.RunDirs.TarFileName)
	}

	if err := extractTarGz(pt.RunDirs.TarFileName, pt.RunDirs.RunTestDir); err != nil {
		return fmt.Errorf("failed to extract pattern file: %w", err)
	}

	if pt.Config.Tracing {
		fmt.Printf("Extracting Vegeta pattern to: %s\n", pt.RunDirs.RunTestDir)
	}

	if pt.Config.ClientAddress != "localhost" {
		patternFile := pt.RunDirs.PatternBase + pt.Config.TestType + ".txt"
		if err := replaceInFile(patternFile, "localhost", pt.Config.ClientAddress); err != nil {
			log.Printf("Warning: failed to replace address in pattern: %v", err)
		}
	}

	return nil
}

// Execute runs a single performance test.
func (pt *PerfTest) Execute(ctx context.Context, testNumber, repetition int, name string, qps, duration int, format ResultFormat) error {
	if pt.Config.EmptyCache {
		if err := EmptyOSCache(); err != nil {
			log.Printf("Warning: failed to empty cache: %v", err)
		}
	}

	pattern := pt.patternFile()

	timestamp := time.Now().Format("20060102150405")
	pt.Config.BinaryFile = fmt.Sprintf("%s_%s_%s_%s_%d_%d_%d.bin",
		timestamp,
		pt.Config.ChainName,
		pt.Config.TestingClient,
		pt.Config.TestType,
		qps,
		duration,
		repetition+1)

	var dirname string
	if pt.Config.VersionedTestReport {
		dirname = "./perf/reports/" + BinaryDir + "/"
	} else {
		dirname = pt.RunDirs.RunTestDir + "/" + BinaryDir + "/"
	}

	if err := os.MkdirAll(dirname, 0755); err != nil {
		return fmt.Errorf("failed to create binary directory: %w", err)
	}

	pt.Config.BinaryFileFullPathname = dirname + pt.Config.BinaryFile

	maxRepDigits := strconv.Itoa(format.MaxRepetitionDigits)
	maxQpsDigits := strconv.Itoa(format.MaxQpsDigits)
	maxDurDigits := strconv.Itoa(format.MaxDurationDigits)
	load := "qps"
	if pt.isSubscription() {
		load = "conn"
	}
	fmt.Printf("[%d.%"+maxRepDigits+"d] %s: executes test %s: %"+maxQpsDigits+"d time: %"+maxDurDigits+"d -> ",
		testNumber, repetition+1, pt.Config.TestingClient, load, qps, duration)

	targets, err := pt.loadTargets(pattern)
	if err != nil {
		return fmt.Errorf("failed to load targets: %w", err)
	}

	var (
		metrics *vegeta.Metrics
		results attackResults
	)
	sampler := pt.startNodeSampler()
	if pt.isSubscription() {
		// With subscriptions the qps column is the number of WebSocket connections.
		reqs := make([][]byte, len(targets))
		for i, target := range targets {
			reqs[i] = target.Body
		}
		var clients []ClientClass
		if pattern, _, err := ReadPatternHeader(pt.Config.VegetaPatternTarFile); err == nil && pattern != nil {
			clients = pattern.Clients
		}
		metrics, results, err = runClientSubscriptions(ctx, WSURL(pt.Config.ClientAddress, pt.Config.WSAddress), NodeURL(pt.Config.ClientAddress), reqs, clients, pt.Config.SubscribeSeed, qps, time.Duration(duration)*time.Second, pt.Config.BinaryFileFullPathname)
		if err != nil {
			err = fmt.Errorf("subscription test failed: %w", err)
		}
	} else {
		metrics, results, err = pt.runVegetaAttack(ctx, targets, qps, time.Duration(duration)*time.Second, pt.Config.BinaryFileFullPathname)
		if err != nil {
			err = fmt.Errorf("vegeta attack failed: %w", err)
		}
	}
	var node *NodeInfo
	if sampler != nil {
		node = sampler.stop()
	}
	if err != nil {
		return err
	}

	if pt.Config.CheckServerAlive {
		if !IsProcessRunning(pt.Config.ProcessName()) {
			fmt.Println("test failed: server is Dead")
			return fmt.Errorf("server died during test")
		}
	}

	return pt.processResults(testNumber, repetition, name, qps, duration, metrics, results, node)
}

// ExecuteSequence executes a sequence of performance tests.
func (pt *PerfTest) ExecuteSequence(ctx context.Context, sequence TestSequence, tag string) error {
	testNumber := 1

	pattern := pt.patternFile()

	if pt.isJSONL() {
		url := pt.jsonlURL()
		if pt.isSubscription() {
			url = WSURL(pt.Config.ClientAddress, pt.Config.WSAddress)
		}
		fmt.Printf("Test on port: %s\n", url)
		if pt.isSubscription() {
			fmt.Printf("Subscribe order seed: %d\n", pt.Config.SubscribeSeed)
		}
	} else if file, err := os.Open(pattern); err == nil {
		scanner := bufio.NewScanner(file)
		if scanner.Scan() {
			var vt VegetaTarget
			if json.Unmarshal([]byte(scanner.Text()), &vt) == nil {
				fmt.Printf("Test on port: %s\n", vt.URL)
			}
		}
		file.Close()
	}

	maxQpsDigits, maxDurationDigits := MaxQpsAndDurationDigits(sequence)
	resultFormat := ResultFormat{
		MaxRepetitionDigits: CountDigits(pt.Config.Repetitions),
		MaxQpsDigits:        maxQpsDigits,
		MaxDurationDigits:   maxDurationDigits,
	}

	for _, test := range sequence {
		for rep := range pt.Config.Repetitions {
			if test.QPS > 0 {
				if err := pt.Execute(ctx, testNumber, rep, tag, test.QPS, test.Duration, resultFormat); err != nil {
					if pt.Config.CreateTestReport {
						pt.Report.WriteTestFailure(test.QPS, test.Duration, rep, err)
					}
					return err
				}
			} else {
				time.Sleep(time.Duration(test.Duration) * time.Second)
			}

			time.Sleep(time.Duration(pt.Config.WaitingTime) * time.Second)
		}
		testNumber++
		fmt.Println()
	}

	return nil
}

// loadTargets loads Vegeta targets from a pattern file.
func (pt *PerfTest) loadTargets(filepath string) ([]vegeta.Target, error) {
	file, err := os.Open(filepath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	const maxCapacity = 1024 * 1024
	var targets []vegeta.Target
	scanner := bufio.NewScanner(file)
	buffer := make([]byte, 0, maxCapacity)
	scanner.Buffer(buffer, maxCapacity)

	jsonl, jsonlURL := pt.isJSONL(), pt.jsonlURL()
	first := true
	for lineNum := 1; scanner.Scan(); lineNum++ {
		line := scanner.Text()
		if line == "" {
			continue
		}
		// The header of a JSONL pattern describes it and is not sent; it can only be its first line.
		if _, ok := ParsePatternHeader(scanner.Bytes()); ok && jsonl {
			if !first {
				return nil, fmt.Errorf("line %d: a pattern header, only the first line can hold it", lineNum)
			}
			first = false
			continue
		}
		first = false

		var vt VegetaTarget
		if jsonl {
			if !json.Valid([]byte(line)) {
				return nil, fmt.Errorf("failed to parse request: not JSON: %.100s", line)
			}
			vt = VegetaTarget{Method: "POST", URL: jsonlURL, Body: []byte(line), Header: map[string][]string{"Content-Type": {"application/json"}}}
		} else if err := json.Unmarshal([]byte(line), &vt); err != nil {
			return nil, fmt.Errorf("failed to parse target: %w", err)
		}

		targetURL := vt.URL
		// The method, or the id with ByID, rides in the URL fragment, which is never sent, so each result tells its request.
		if key := pt.resultKey(vt.Body); key != "" {
			targetURL += "#" + url.PathEscape(key)
		}
		target := vegeta.Target{
			Method: vt.Method,
			URL:    targetURL,
			Body:   vt.Body,
			Header: make(http.Header),
		}

		for k, v := range vt.Header {
			for _, vv := range v {
				target.Header.Set(k, vv)
			}
		}

		targets = append(targets, target)
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	if len(targets) == 0 {
		return nil, fmt.Errorf("no targets found in pattern file")
	}

	return targets, nil
}

// bodyHeadBytes is the part of each response body kept in memory: enough for any JSON-RPC error,
// while a full body (about 1 GB for a struct-log trace) times the requests in flight exhausts the RAM.
const bodyHeadBytes = 64 << 10

// bodySizeHeader carries the full body size from headTransport to the attack loop, which removes it.
const bodySizeHeader = "X-Rpc-Perf-Body-Size"

// headTransport keeps only the first keep bytes of each response body and discards the rest,
// still reading it to the end so that a body cut by the server fails the request.
type headTransport struct {
	base http.RoundTripper
	keep int64
}

func (t headTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &headBody{ReadCloser: resp.Body, header: resp.Header, left: t.keep}
	return resp, nil
}

type headBody struct {
	io.ReadCloser
	header http.Header
	left   int64
	size   int64
}

func (b *headBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		rest, err := io.Copy(io.Discard, b.ReadCloser)
		b.size += rest
		if err != nil {
			return 0, err
		}
		b.header.Set(bodySizeHeader, strconv.FormatInt(b.size, 10))
		return 0, io.EOF
	}
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.left)])
	b.left -= int64(n)
	b.size += int64(n)
	if err == io.EOF {
		b.header.Set(bodySizeHeader, strconv.FormatInt(b.size, 10))
	}
	return n, err
}

// runVegetaAttack executes a Vegeta attack using the library.
// It also returns the JSON-RPC error responses by message and the empty results: they come with HTTP 200,
// so vegeta counts them as successes.
func (pt *PerfTest) runVegetaAttack(ctx context.Context, targets []vegeta.Target, qps int, duration time.Duration, outputFile string) (*vegeta.Metrics, attackResults, error) {
	rate := vegeta.Rate{Freq: qps, Per: time.Second}
	targeter := vegeta.NewStaticTargeter(targets...)

	timeout, _ := time.ParseDuration(pt.Config.VegetaResponseTimeout)
	maxConnInt, _ := strconv.Atoi(pt.Config.MaxConnection)
	maxBody, _ := strconv.Atoi(pt.Config.MaxBodyRsp)

	tr := &http.Transport{
		DisableCompression:  pt.Config.DisableHttpCompression,
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        maxConnInt,
		MaxIdleConnsPerHost: maxConnInt,
		MaxConnsPerHost:     maxConnInt,
	}

	customClient := &http.Client{
		Transport: tr,
	}
	if maxBody >= 0 {
		customClient.Transport = headTransport{base: tr, keep: int64(max(maxBody, bodyHeadBytes))}
	}

	// Vegeta v12 reads MaxBody bytes then drains the remainder with
	// io.Copy(io.Discard, r.Body). If the drain fails (e.g. server RST on a
	// keepalive connection), res.Code stays 0 and the request is counted as
	// failed even though a 200 OK was received.
	// With MaxBody(-1) Vegeta reads the full body; the drain is then a no-op
	// (0 bytes remaining), res.Code is always set correctly, and success
	// counting matches Python/vegeta-CLI behaviour.
	//
	// The whole body is still read, by headTransport, but only its head is kept in memory and only
	// its first MaxBodyRsp bytes are written to the binary file, as vegeta's -max-body did: full
	// bodies made the file grow by the response size (tens of GB per test for eth_getLogs), and its
	// single writer fell behind the attack, piling up results in memory and draining them for
	// minutes after the attack ended.
	//
	// High workers() counts can saturate server resources.
	//
	attacker := vegeta.NewAttacker(
		vegeta.Client(customClient),
		vegeta.Timeout(timeout),
		vegeta.Workers(vegeta.DefaultWorkers),
		vegeta.MaxBody(-1),
	)

	out, err := os.Create(outputFile)
	if err != nil {
		return nil, attackResults{}, fmt.Errorf("failed to create output file: %w", err)
	}
	defer out.Close()

	encoder := vegeta.NewEncoder(out)

	var metrics vegeta.Metrics
	results := attackResults{rpcErrors: map[string]int{}, apis: map[string]*apiResult{}}
	resultCh := attacker.Attack(targeter, rate, duration, "vegeta-attack")
	for {
		select {
		case result := <-resultCh:
			if result == nil {
				metrics.Close()
				tr.CloseIdleConnections()
				return &metrics, results, nil
			}
			if size := result.Headers.Get(bodySizeHeader); size != "" {
				result.BytesIn, _ = strconv.ParseUint(size, 10, 64)
				result.Headers.Del(bodySizeHeader)
			}
			results.add(result)
			metrics.Add(result)
			if maxBody >= 0 && len(result.Body) > maxBody {
				result.Body = result.Body[:maxBody]
			}
			if err := encoder.Encode(result); err != nil {
				log.Printf("Warning: failed to encode result: %v", err)
			}
		case <-ctx.Done():
			return nil, attackResults{}, ctx.Err()
		}
	}
}

// RPCErrorKind drops what nodes append after the first colon (addresses, amounts, revert reasons),
// so that errors of the same kind are counted together.
func RPCErrorKind(msg string) string {
	kind, _, _ := strings.Cut(msg, ":")
	return strings.TrimSpace(kind)
}

// rpcErrorMessage reports whether body is a JSON-RPC error response and returns its message.
// Only the head is scanned for a top-level "error" ahead of any "result", so a result that embeds
// an "error" field (e.g. a call trace) is not taken for an error, and successful bodies are never decoded.
func rpcErrorMessage(body []byte) (string, bool) {
	head := body[:min(len(body), 128)]
	errAt := bytes.Index(head, []byte(`"error"`))
	if errAt < 0 {
		return "", false
	}
	if resAt := bytes.Index(head, []byte(`"result"`)); resAt >= 0 && resAt < errAt {
		return "", false
	}
	var resp struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.Error == nil {
		return "", false
	}
	return resp.Error.Message, true
}

// emptyResult reports whether body is a JSON-RPC response whose result is null or an empty list.
// Such responses are short, so longer bodies are never decoded.
func emptyResult(body []byte) bool {
	if len(body) > 128 {
		return false
	}
	var resp struct {
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return false
	}
	result := bytes.Join(bytes.Fields(resp.Result), nil)
	return bytes.Equal(result, []byte("null")) || bytes.Equal(result, []byte("[]"))
}

// formatEmpty returns " empty=N (P%)" for the results that are null or an empty list, or "" when there are none.
func formatEmpty(empty int, requests uint64) string {
	if empty == 0 || requests == 0 {
		return ""
	}
	return fmt.Sprintf(" empty=%d (%.2f%%)", empty, 100*float64(empty)/float64(requests))
}

// processResults processes the vegeta metrics and generates reports.
func (pt *PerfTest) processResults(testNumber, repetition int, name string, qps, duration int, metrics *vegeta.Metrics, results attackResults, node *NodeInfo) error {
	minLatency := FormatDuration(metrics.Latencies.Min)
	mean := FormatDuration(metrics.Latencies.Mean)
	p50 := FormatDuration(metrics.Latencies.P50)
	p90 := FormatDuration(metrics.Latencies.P90)
	p95 := FormatDuration(metrics.Latencies.P95)
	p99 := FormatDuration(metrics.Latencies.P99)
	maxLatency := FormatDuration(metrics.Latencies.Max)

	successRatio := fmt.Sprintf("%.2f%%", metrics.Success*100)

	errorMsg := ""
	if len(metrics.Errors) > 0 {
		errorMap := make(map[string]int)
		for _, err := range metrics.Errors {
			errorMap[err]++
		}

		const MaxErrorsToDisplay = 1
		errorsToDisplay := 0
		for errStr, count := range errorMap {
			if errorsToDisplay >= MaxErrorsToDisplay {
				break
			}
			if errorMsg != "" {
				errorMsg += "; "
			}
			errorMsg += fmt.Sprintf("%s (x%d)", errStr, count)
			errorsToDisplay++
		}
		if errorsToDisplay < len(errorMap) {
			errorMsg += fmt.Sprintf(" (+%d more)", len(errorMap)-errorsToDisplay)
		}
	}

	var resultRecord string
	if pt.Config.MorePercentiles {
		resultRecord = fmt.Sprintf("success=%7s lat=[p50=%8s  p90=%8s  p95=%8s  p99=%8s  max=%8s]",
			successRatio, p50, p90, p95, p99, maxLatency)
	} else {
		resultRecord = fmt.Sprintf("success=%7s lat=[max=%8s]", successRatio, maxLatency)
	}
	if errorMsg != "" {
		resultRecord += fmt.Sprintf(" error=%s", errorMsg)
	}
	resultRecord += formatRPCErrors(results.rpcErrors, metrics.Requests)
	resultRecord += formatEmpty(results.empty, metrics.Requests)
	ok := OKMetrics{Latencies: results.ok}
	if metrics.Requests > 0 {
		ok.Ratio = float64(results.okRequests) / float64(metrics.Requests)
	}
	resultRecord += formatOKResults(ok, pt.Config.MorePercentiles)
	fmt.Println(resultRecord)
	lines := formatAPIResults(results.apis, pt.Config.MorePercentiles)
	switch {
	case pt.isSubscription():
		lines = formatSubscriptionResults(results.apis, pt.Config.MorePercentiles)
	case pt.Config.ByID:
		lines = formatIDResults(results.apis, pt.Config.MorePercentiles)
	}
	for _, line := range append(lines, results.blocks...) {
		fmt.Println(line)
	}
	if node != nil {
		fmt.Println(formatNode(node))
	}

	if errorMsg != "" && pt.Config.HaltOnVegetaError {
		return fmt.Errorf("test failed: %s", errorMsg)
	}

	if successRatio == "0.00%" {
		return fmt.Errorf("test failed: ratio is 0.00%%")
	}

	if pt.Config.CreateTestReport {
		testMetrics := &PerfMetrics{
			ClientName:    name,
			TestNumber:    testNumber,
			Repetition:    repetition,
			QPS:           qps,
			Duration:      duration,
			MinLatency:    minLatency,
			Mean:          mean,
			P50:           p50,
			P90:           p90,
			P95:           p95,
			P99:           p99,
			MaxLatency:    maxLatency,
			SuccessRatio:  successRatio,
			Error:         errorMsg,
			OK:            ok,
			VegetaMetrics: metrics,
			Node:          node,
		}
		if !pt.Config.ByID {
			testMetrics.APIs = apiInfos(results.apis)
		}

		if err := pt.Report.WriteTestReport(testMetrics); err != nil {
			return fmt.Errorf("failed to write test report: %w", err)
		}
	}

	if pt.Config.InstantReport {
		printInstantReport(metrics)
	}

	return nil
}

// printInstantReport prints detailed metrics to the console.
func printInstantReport(metrics *vegeta.Metrics) {
	fmt.Println("\n=== Detailed Metrics ===")
	fmt.Printf("Requests:      %d\n", metrics.Requests)
	fmt.Printf("Duration:      %v\n", metrics.Duration)
	fmt.Printf("Rate:          %.2f req/s\n", metrics.Rate)
	fmt.Printf("Throughput:    %.2f req/s\n", metrics.Throughput)
	fmt.Printf("Success:       %.2f%%\n", metrics.Success*100)

	fmt.Println("\nLatencies:")
	fmt.Printf("  Min:         %v\n", metrics.Latencies.Min)
	fmt.Printf("  Mean:        %v\n", metrics.Latencies.Mean)
	fmt.Printf("  P50:         %v\n", metrics.Latencies.P50)
	fmt.Printf("  P90:         %v\n", metrics.Latencies.P90)
	fmt.Printf("  P95:         %v\n", metrics.Latencies.P95)
	fmt.Printf("  P99:         %v\n", metrics.Latencies.P99)
	fmt.Printf("  Max:         %v\n", metrics.Latencies.Max)

	fmt.Println("\nStatus Codes:")
	for code, count := range metrics.StatusCodes {
		fmt.Printf("  %s: %d\n", code, count)
	}

	if len(metrics.Errors) > 0 {
		fmt.Println("\nErrors:")
		errorMap := make(map[string]int)
		for _, err := range metrics.Errors {
			errorMap[err]++
		}
		for errStr, count := range errorMap {
			fmt.Printf("  %s: %d\n", errStr, count)
		}
	}

	fmt.Print("========================\n\n")
}

// Compression type constants.
const (
	GzipCompression  = ".gz"
	Bzip2Compression = ".bz2"
	NoCompression    = ""
)

func getCompressionType(filename string) string {
	if strings.HasSuffix(filename, ".tar.gz") || strings.HasSuffix(filename, ".tgz") {
		return GzipCompression
	}
	if strings.HasSuffix(filename, ".tar.bz2") || strings.HasSuffix(filename, ".tbz") {
		return Bzip2Compression
	}
	return NoCompression
}

func autodetectCompression(inFile *os.File) (string, error) {
	compressionType := NoCompression
	tarReader := tar.NewReader(inFile)
	_, err := tarReader.Next()
	if err != nil && !errors.Is(err, io.EOF) {
		if _, err = inFile.Seek(0, io.SeekStart); err != nil {
			return compressionType, err
		}
		if _, err = gzip.NewReader(inFile); err == nil {
			compressionType = GzipCompression
		} else {
			if _, err = inFile.Seek(0, io.SeekStart); err != nil {
				return compressionType, err
			}
			if _, err = tar.NewReader(bzip2.NewReader(inFile)).Next(); err == nil {
				compressionType = Bzip2Compression
			}
		}
	}
	return compressionType, nil
}

func extractTarGz(tarFile, destDir string) error {
	file, err := os.Open(tarFile)
	if err != nil {
		return fmt.Errorf("failed to open archive: %w", err)
	}
	defer file.Close()

	compressionType := getCompressionType(tarFile)
	if compressionType == NoCompression {
		compressionType, err = autodetectCompression(file)
		if err != nil {
			return fmt.Errorf("failed to autodetect compression for archive: %w", err)
		}
		file.Close()
		file, err = os.Open(tarFile)
		if err != nil {
			return err
		}
		defer file.Close()
	}

	var reader io.Reader
	switch compressionType {
	case GzipCompression:
		if reader, err = gzip.NewReader(file); err != nil {
			return fmt.Errorf("failed to create gzip reader: %w", err)
		}
	case Bzip2Compression:
		reader = bzip2.NewReader(file)
	case NoCompression:
		reader = file
	}

	tr := tar.NewReader(reader)

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		target := filepath.Join(destDir, header.Name)

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			outFile, err := os.Create(target)
			if err != nil {
				return err
			}
			if _, err := io.Copy(outFile, tr); err != nil {
				outFile.Close()
				return err
			}
			outFile.Close()
		}
	}

	return nil
}

func copyFile(src, dst string) error {
	sourceFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer sourceFile.Close()

	destFile, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer destFile.Close()

	_, err = io.Copy(destFile, sourceFile)
	return err
}

func replaceInFile(filepath, old, new string) error {
	input, err := os.ReadFile(filepath)
	if err != nil {
		return err
	}
	output := strings.ReplaceAll(string(input), old, new)
	return os.WriteFile(filepath, []byte(output), 0644)
}

// formatRPCErrors summarises JSON-RPC error responses as " rpc_errors=N (P%) top=message (xC)", or "" when there are none.
func formatRPCErrors(rpcErrors map[string]int, requests uint64) string {
	total, topMsg, topCount := 0, "", 0
	for msg, count := range rpcErrors {
		total += count
		if count > topCount || (count == topCount && msg < topMsg) {
			topMsg, topCount = msg, count
		}
	}
	if total == 0 || requests == 0 {
		return ""
	}
	out := fmt.Sprintf(" rpc_errors=%d (%.2f%%) top=%s (x%d)", total, 100*float64(total)/float64(requests), topMsg, topCount)
	if len(rpcErrors) > 1 {
		out += fmt.Sprintf(" (+%d more)", len(rpcErrors)-1)
	}
	return out
}

// attackResults are the JSON-RPC outcomes of one attack, which vegeta does not see.
type attackResults struct {
	rpcErrors  map[string]int        // JSON-RPC error responses by kind
	empty      int                   // results that are null or an empty list
	apis       map[string]*apiResult // by method, or by id with ByID, for targets tagged by loadTargets
	ok         vegeta.LatencyMetrics
	okRequests int
	blocks     []string // in a subscription test, the lines that describe the blocks of the errors
}

// apiInfos returns the rows of the JSON report, nil when there is none.
func apiInfos(apis map[string]*apiResult) map[string]APIInfo {
	if len(apis) == 0 {
		return nil
	}
	infos := make(map[string]APIInfo, len(apis))
	for key, a := range apis {
		errors := 0
		for _, n := range a.errors {
			errors += n
		}
		infos[key] = APIInfo{Requests: a.requests, Errors: errors, Empty: a.empty, Latencies: okLatencies(&a.latencies)}
	}
	return infos
}

type apiResult struct {
	requests  int
	errors    map[string]int // JSON-RPC errors and failed requests, by kind
	empty     int            // results that are null or an empty list
	latencies vegeta.LatencyMetrics
}

// add counts one result and strips the method or id fragment from its URL, so that the .bin holds
// the URL the node received.
func (r *attackResults) add(result *vegeta.Result) {
	base, api, tagged := strings.Cut(result.URL, "#")
	if tagged {
		result.URL = base
		if key, err := url.PathUnescape(api); err == nil {
			api = key
		}
	}
	kind, empty := "", false
	if result.Code == http.StatusOK {
		if msg, ok := rpcErrorMessage(result.Body); ok {
			kind = RPCErrorKind(msg)
			r.rpcErrors[kind]++
		} else if emptyResult(result.Body) {
			empty = true
			r.empty++
		}
	} else if result.Error != "" {
		kind = "request failed"
	} else {
		kind = fmt.Sprintf("http %d", result.Code)
	}
	if kind == "" {
		r.ok.Add(result.Latency)
		r.okRequests++
	}
	if !tagged {
		return
	}
	a := r.apis[api]
	if a == nil {
		a = &apiResult{errors: map[string]int{}}
		r.apis[api] = a
	}
	a.requests++
	a.latencies.Add(result.Latency)
	if kind != "" {
		a.errors[kind]++
	}
	if empty {
		a.empty++
	}
}

// resultKey returns the key the results of a request are split by: its id with ByID, its method
// with Verbose, or "" when they are not split.
func (pt *PerfTest) resultKey(body []byte) string {
	switch {
	case pt.Config.ByID:
		return jsonrpcID(body)
	case pt.Config.Verbose:
		return jsonrpcMethod(body)
	}
	return ""
}

// jsonrpcID returns the id of a JSON-RPC request body as text: a string id unquoted, a number as written.
func jsonrpcID(body []byte) string {
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(body, &req) != nil || len(req.ID) == 0 {
		return ""
	}
	var id string
	if json.Unmarshal(req.ID, &id) == nil {
		return id
	}
	return string(req.ID)
}

// jsonrpcMethod returns the method of a JSON-RPC request body, or "" if it has none.
func jsonrpcMethod(body []byte) string {
	var req struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(body, &req) != nil {
		return ""
	}
	return req.Method
}

// formatAPIResults returns a table of the requests of each API, its share of the attack, its
// results, empty results and errors and its latencies (p50, p99 and max, plus p90 and p95 with morePercentiles),
// the largest share first.
func formatAPIResults(apis map[string]*apiResult, morePercentiles bool) []string {
	names := slices.Collect(maps.Keys(apis))
	sort.Slice(names, func(i, j int) bool {
		ai, aj := apis[names[i]], apis[names[j]]
		return ai.requests > aj.requests || (ai.requests == aj.requests && names[i] < names[j])
	})
	return formatResults("api", names, apis, morePercentiles)
}

// formatIDResults returns the table of formatAPIResults by request id, ordered by the number the ids
// start with, as in "3-sload-storm", then by id.
func formatIDResults(ids map[string]*apiResult, morePercentiles bool) []string {
	names := slices.Collect(maps.Keys(ids))
	sort.Slice(names, func(i, j int) bool {
		ni, iok := leadingNumber(names[i])
		nj, jok := leadingNumber(names[j])
		if iok != jok {
			return iok
		}
		if ni != nj {
			return ni < nj
		}
		return names[i] < names[j]
	})
	return formatResults("id", names, ids, morePercentiles)
}

// leadingNumber returns the number a name starts with, if any.
func leadingNumber(name string) (int, bool) {
	end := strings.IndexFunc(name, func(r rune) bool { return r < '0' || r > '9' })
	if end < 0 {
		end = len(name)
	}
	n, err := strconv.Atoi(name[:end])
	return n, err == nil
}

// formatResults returns the table of the results of names, in this order, under the column title.
func formatResults(title string, names []string, results map[string]*apiResult, morePercentiles bool) []string {
	total := 0
	for _, name := range names {
		total += results[name].requests
	}
	return formatShares(title, names, results, morePercentiles, func(name string) string {
		return fmt.Sprintf("%5.1f%%", 100*float64(results[name].requests)/float64(total))
	})
}

// formatShares returns the table of formatResults with the share column of each row given by share.
func formatShares(title string, names []string, results map[string]*apiResult, morePercentiles bool, share func(name string) string) []string {
	if len(names) == 0 {
		return nil
	}
	width := 30
	for _, name := range names {
		width = max(width, len(name))
	}
	quantiles := []float64{0.50, 0.99}
	header := fmt.Sprintf("      %-*s %7s %6s %8s %8s %8s %9s %9s %9s", width, title, "reqs", "share", "result", "empty", "error", "p50", "p99", "max")
	if morePercentiles {
		quantiles = []float64{0.50, 0.90, 0.95, 0.99}
		header = fmt.Sprintf("      %-*s %7s %6s %8s %8s %8s %9s %9s %9s %9s %9s", width, title, "reqs", "share", "result", "empty", "error", "p50", "p90", "p95", "p99", "max")
	}
	lines := []string{header}
	for _, name := range names {
		a := results[name]
		failed := 0
		for _, n := range a.errors {
			failed += n
		}
		pct := func(n int) float64 { return 100 * float64(n) / float64(a.requests) }
		var line strings.Builder
		fmt.Fprintf(&line, "      %-*s %7d %6s %7.1f%% %7.1f%% %7.1f%%", width, name, a.requests, share(name), pct(a.requests-failed), pct(a.empty), pct(failed))
		for _, q := range quantiles {
			fmt.Fprintf(&line, " %9s", FormatDuration(a.latencies.Quantile(q)))
		}
		fmt.Fprintf(&line, " %9s", FormatDuration(a.latencies.Max))
		line.WriteString(formatTopError(a.errors))
		lines = append(lines, line.String())
	}
	return lines
}

// formatTopError returns "  top=kind (xN)", plus "(+M more)" for other kinds, or "" with no errors.
func formatTopError(errors map[string]int) string {
	topKind, topCount := "", 0
	for kind, n := range errors {
		if n > topCount || (n == topCount && kind < topKind) {
			topKind, topCount = kind, n
		}
	}
	if topCount == 0 {
		return ""
	}
	out := fmt.Sprintf("  top=%s (x%d)", topKind, topCount)
	if len(errors) > 1 {
		out += fmt.Sprintf(" (+%d more)", len(errors)-1)
	}
	return out
}

// JSONLTestType returns the test name of a JSONL pattern: the method of its requests, or "mixed".
func JSONLTestType(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	name := ""
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 1024*1024), 1024*1024)
	for scanner.Scan() {
		if scanner.Text() == "" {
			continue
		}
		if _, ok := ParsePatternHeader(scanner.Bytes()); ok {
			continue
		}
		method := jsonrpcMethod(scanner.Bytes())
		if name != "" && method != name {
			return "mixed", nil
		}
		name = method
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	if name == "" {
		return "", fmt.Errorf("no JSON-RPC request in %s", path)
	}
	return name, nil
}

// formatOKResults returns the rate of the OK responses and their p99, or all their percentiles with morePercentiles.
func formatOKResults(ok OKMetrics, morePercentiles bool) string {
	ratio := fmt.Sprintf("%.2f%%", ok.Ratio*100)
	l := &ok.Latencies
	if morePercentiles {
		return fmt.Sprintf(" rpc_success=%7s lat_ok=[p50=%8s  p90=%8s  p95=%8s  p99=%8s  max=%8s]", ratio,
			formatOKDuration(okQuantile(l, 0.50)), formatOKDuration(okQuantile(l, 0.90)), formatOKDuration(okQuantile(l, 0.95)),
			formatOKDuration(okQuantile(l, 0.99)), formatOKDuration(l.Max))
	}
	return fmt.Sprintf(" rpc_success=%7s p99_ok=%8s", ratio, formatOKDuration(okQuantile(l, 0.99)))
}
