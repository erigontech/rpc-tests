package compare

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	jsoniter "github.com/json-iterator/go"

	"github.com/erigontech/rpc-tests/internal/config"
	"github.com/erigontech/rpc-tests/internal/jsondiff"
	"github.com/erigontech/rpc-tests/internal/testdata"
)

var json = jsoniter.ConfigCompatibleWithStandardLibrary

var bufPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

var (
	ErrDiffTimeout  = errors.New("diff timeout")
	ErrDiffMismatch = errors.New("diff mismatch")
)

const (
	externalToolTimeout = 30 * time.Second

	// referenceOutputLimit is in the error Geth answers when a trace exceeds the output limits
	// of its tracer, which are fixed in its code. The node under test may have no such limit.
	referenceOutputLimit = "trace output limit exceeded"
)

// ProcessResponse compares actual response against expected, handling all "don't care" cases.
// This is the v2 equivalent of v1's processResponse method.
// notComparable, when set, is consulted once the two responses are known to differ and
// before any file is written: if it reports true the responses cannot be compared at all
// (e.g. the two nodes resolved a block tag to different blocks) and the outcome is marked
// inconclusive, skipping the dump and the diff.
func ProcessResponse(
	response, referenceResponse, responseInFile any,
	cfg *config.Config,
	outputDir, daemonFile, expRspFile, diffFile string,
	outcome *testdata.TestOutcome,
	ignoreFields []string,
	notComparable func() bool,
) {
	var expectedResponse any
	if referenceResponse != nil {
		expectedResponse = referenceResponse
	} else {
		expectedResponse = responseInFile
	}

	if cfg.WithoutCompareResults {
		err := dumpJSONs(cfg.ForceDumpJSONs, daemonFile, expRspFile, outputDir, response, expectedResponse, &outcome.Metrics)
		if err != nil {
			outcome.Error = err
			return
		}
		outcome.Success = true
		return
	}

	ignorePatterns := compileIgnorePatterns(ignoreFields)

	// Fast path: structural equality check (if equal, ignoreFields don't matter)
	if compareResponses(response, expectedResponse) {
		outcome.Metrics.EqualCount++
		err := dumpJSONs(cfg.ForceDumpJSONs, daemonFile, expRspFile, outputDir, response, expectedResponse, &outcome.Metrics)
		if err != nil {
			outcome.Error = err
			return
		}
		outcome.Success = true
		return
	}

	// Check "don't care" conditions
	responseMap, respIsMap := response.(map[string]any)
	expectedMap, expIsMap := expectedResponse.(map[string]any)
	if respIsMap && expIsMap {
		_, responseHasResult := responseMap["result"]
		expectedResult, expectedHasResult := expectedMap["result"]
		_, responseHasError := responseMap["error"]
		expectedError, expectedHasError := expectedMap["error"]

		// Null expected result with a non-nil reference -> accept
		if responseHasResult && expectedHasResult && expectedResult == nil && referenceResponse == nil {
			err := dumpJSONs(cfg.ForceDumpJSONs, daemonFile, expRspFile, outputDir, response, expectedResponse, &outcome.Metrics)
			if err != nil {
				outcome.Error = err
				return
			}
			outcome.Success = true
			return
		}
		// Null expected error -> accept
		if responseHasError && expectedHasError && expectedError == nil {
			err := dumpJSONs(cfg.ForceDumpJSONs, daemonFile, expRspFile, outputDir, response, expectedResponse, &outcome.Metrics)
			if err != nil {
				outcome.Error = err
				return
			}
			outcome.Success = true
			return
		}
		// Empty expected (just "jsonrpc" + "id") -> accept
		if !expectedHasResult && !expectedHasError && len(expectedMap) == 2 {
			err := dumpJSONs(cfg.ForceDumpJSONs, daemonFile, expRspFile, outputDir, response, expectedResponse, &outcome.Metrics)
			if err != nil {
				outcome.Error = err
				return
			}
			outcome.Success = true
			return
		}
		// Result with a reference that hit its own output limit -> nothing to compare with
		if responseHasResult && referenceResponse != nil && hasErrorMessage(expectedError, referenceOutputLimit) {
			err := dumpJSONs(cfg.ForceDumpJSONs, daemonFile, expRspFile, outputDir, response, expectedResponse, &outcome.Metrics)
			if err != nil {
				outcome.Error = err
				return
			}
			outcome.NotComparable = "the reference node answered " + referenceOutputLimit
			return
		}
		// Both have error and DoNotCompareError -> compare only error code, ignore message
		if responseHasError && expectedHasError && cfg.DoNotCompareError {
			respErrMap, respErrIsMap := responseMap["error"].(map[string]any)
			expErrMap, expErrIsMap := expectedMap["error"].(map[string]any)
			if respErrIsMap && expErrIsMap && jsonValuesEqual(respErrMap["code"], expErrMap["code"]) {
				err := dumpJSONs(cfg.ForceDumpJSONs, daemonFile, expRspFile, outputDir, response, expectedResponse, &outcome.Metrics)
				if err != nil {
					outcome.Error = err
					return
				}
				outcome.Success = true
				return
			}
		}
	}

	// The responses differ: before paying for the dump and the diff, let the caller veto the
	// comparison. Two responses that answer different questions produce a diff of pure noise.
	if notComparable != nil && notComparable() {
		outcome.Inconclusive = true
		return
	}

	// Detailed comparison: dump files and run diff
	err := dumpJSONs(true, daemonFile, expRspFile, outputDir, response, expectedResponse, &outcome.Metrics)
	if err != nil {
		outcome.Error = err
		return
	}

	var same bool
	if cfg.DiffKind == config.JsonDiffGo {
		outcome.Metrics.ComparisonCount++
		opts := &jsondiff.Options{
			SortArrays:     true,
			IgnorePatterns: ignorePatterns,
			// A fixture holds the cost of the node under test itself, so there it must not change.
			IgnoreHaltedOpCost: referenceResponse != nil,
		}
		var expected, actual any
		if respIsMap && expIsMap {
			expected, actual = expectedMap, responseMap
		} else {
			responseArray, respIsArray := response.([]any)
			expectedArray, expIsArray := expectedResponse.([]any)
			if !respIsArray || !expIsArray {
				outcome.Error = errors.New("cannot compare JSON objects (neither maps nor arrays)")
				return
			}
			expected, actual = expectedArray, responseArray
		}
		diff := jsondiff.DiffJSON(expected, actual, opts)
		same = len(diff) == 0
		diffString := jsondiff.DiffString(expected, actual, opts)
		if writeErr := os.WriteFile(diffFile, []byte(diffString), 0644); writeErr != nil {
			outcome.Error = writeErr
			return
		}
		if !same {
			outcome.Error = ErrDiffMismatch
			if cfg.ReqTestNum != -1 {
				outcome.ColoredDiff = jsondiff.ColoredString(expected, actual, opts)
			}
			outcome.ErrorDetails = &testdata.ErrorDetails{
				Message:          ErrDiffMismatch.Error(),
				ActualResponse:   response,
				ExpectedResponse: expectedResponse,
				Diff:             diffString,
			}
		}
	} else {
		same, err = compareJSON(cfg, daemonFile, expRspFile, diffFile, &outcome.Metrics)
		if err != nil {
			outcome.Error = err
			return
		}
		if !same {
			diffContent, _ := os.ReadFile(diffFile)
			outcome.Error = ErrDiffMismatch
			outcome.ErrorDetails = &testdata.ErrorDetails{
				Message:          ErrDiffMismatch.Error(),
				ActualResponse:   response,
				ExpectedResponse: expectedResponse,
				Diff:             string(diffContent),
			}
		}
	}

	if same && !cfg.ForceDumpJSONs {
		_ = os.Remove(daemonFile)
		_ = os.Remove(expRspFile)
		_ = os.Remove(diffFile)
	}

	outcome.Success = same
}

// hasErrorMessage reports whether the message of a JSON-RPC error object contains text.
func hasErrorMessage(rpcError any, text string) bool {
	errMap, _ := rpcError.(map[string]any)
	message, _ := errMap["message"].(string)
	return strings.Contains(message, text)
}

// compareResponses does a fast structural equality check.
func compareResponses(lhs, rhs any) bool {
	leftMap, leftIsMap := lhs.(map[string]any)
	rightMap, rightIsMap := rhs.(map[string]any)
	if leftIsMap && rightIsMap {
		return mapsEqual(leftMap, rightMap)
	}
	leftArray, leftIsArray := lhs.([]map[string]any)
	rightArray, rightIsArray := rhs.([]map[string]any)
	if leftIsArray && rightIsArray {
		return arrayEqual(leftArray, rightArray)
	}
	return jsonValuesEqual(lhs, rhs)
}

// jsonValuesEqual compares two JSON-decoded values without reflection for common types.
// JSON only produces: string, float64, bool, nil, map[string]any, []any.
func jsonValuesEqual(lhs, rhs any) bool {
	if lhs == nil && rhs == nil {
		return true
	}
	if lhs == nil || rhs == nil {
		return false
	}
	switch l := lhs.(type) {
	case string:
		r, ok := rhs.(string)
		return ok && l == r
	case float64:
		r, ok := rhs.(float64)
		return ok && l == r
	case bool:
		r, ok := rhs.(bool)
		return ok && l == r
	case map[string]any:
		r, ok := rhs.(map[string]any)
		return ok && mapsEqual(l, r)
	case []any:
		r, ok := rhs.([]any)
		if !ok || len(l) != len(r) {
			return false
		}
		for i := range l {
			if !jsonValuesEqual(l[i], r[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(lhs, rhs)
	}
}

func mapsEqual(lhs, rhs map[string]any) bool {
	if len(lhs) != len(rhs) {
		return false
	}
	for k, lv := range lhs {
		rv, ok := rhs[k]
		if !ok || !jsonValuesEqual(lv, rv) {
			return false
		}
	}
	return true
}

func arrayEqual(lhs, rhs []map[string]any) bool {
	if len(lhs) != len(rhs) {
		return false
	}
	for i := range lhs {
		if !mapsEqual(lhs[i], rhs[i]) {
			return false
		}
	}
	return true
}

// marshalToFile marshals a value to JSON and writes it to a file using a pooled buffer.
// jsoniter's SetIndent does not re-indent nested objects stored as lazy raw values, so
// we re-indent the output with the standard library to guarantee correct formatting.
func marshalToFile(value any, filename string, metrics *testdata.TestMetrics) error {
	buf := bufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer bufPool.Put(buf)

	start := time.Now()
	if err := json.NewEncoder(buf).Encode(value); err != nil {
		return err
	}
	metrics.MarshallingTime += time.Since(start)

	var indented bytes.Buffer
	if err := stdjson.Indent(&indented, bytes.TrimRight(buf.Bytes(), "\n"), "", "  "); err != nil {
		return fmt.Errorf("indent error: %w", err)
	}
	indented.WriteByte('\n')

	if err := os.WriteFile(filename, indented.Bytes(), 0644); err != nil {
		return fmt.Errorf("exception on file write: %w", err)
	}
	return nil
}

// dumpJSONs writes actual/expected responses to files if needed.
func dumpJSONs(dump bool, daemonFile, expRspFile, outputDir string, response, expectedResponse any, metrics *testdata.TestMetrics) error {
	if !dump {
		return nil
	}

	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return fmt.Errorf("exception on makedirs: %s %w", outputDir, err)
	}

	if daemonFile != "" {
		if err := marshalToFile(response, daemonFile, metrics); err != nil {
			return err
		}
	}

	if expRspFile != "" {
		if err := marshalToFile(expectedResponse, expRspFile, metrics); err != nil {
			return err
		}
	}
	return nil
}

// compareJSON dispatches to the appropriate external diff tool.
func compareJSON(cfg *config.Config, daemonFile, expRspFile, diffFile string, metrics *testdata.TestMetrics) (bool, error) {
	metrics.ComparisonCount++

	// Both diff and json-diff exit 1 for "files differ", so the exit code alone
	// cannot tell a real tool failure apart from a mismatch. Capturing stderr to
	// a file is what makes the difference observable.
	errorFile := diffFile + ".err"
	defer func() { _ = os.Remove(errorFile) }()

	switch cfg.DiffKind {
	case config.JsonDiffTool:
		return runExternalCompare(true, errorFile, expRspFile, daemonFile, diffFile)
	case config.DiffTool:
		return runExternalCompare(false, errorFile, expRspFile, daemonFile, diffFile)
	default:
		return false, fmt.Errorf("unknown JSON diff kind: %d", cfg.DiffKind)
	}
}

// runExternalCompare runs json-diff or diff as an external process with timeout.
func runExternalCompare(useJsonDiff bool, errorFile, file1, file2, diffFile string) (bool, error) {
	var cmdStr string
	if useJsonDiff {
		if _, err := exec.LookPath("json-diff"); err != nil {
			// Fall back to regular diff
			useJsonDiff = false
		}
	}

	if useJsonDiff {
		cmdStr = fmt.Sprintf("json-diff -s %s %s > %s 2> %s", file1, file2, diffFile, errorFile)
	} else {
		cmdStr = fmt.Sprintf("diff %s %s > %s 2> %s", file1, file2, diffFile, errorFile)
	}

	ctx, cancel := context.WithTimeout(context.Background(), externalToolTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
	if err := cmd.Run(); err != nil {
		// Both tools return 1 when the files differ, which is not an error for us.
		// A genuine failure is recognised from the stderr file checked below.
		var exitErr *exec.ExitError
		if !(errors.As(err, &exitErr) && exitErr.ExitCode() == 1) {
			return false, fmt.Errorf("external compare command failed: %w", err)
		}
	}

	// Check error file
	if errorFile != "/dev/null" {
		fi, err := os.Stat(errorFile)
		if err == nil && fi.Size() > 0 {
			if !useJsonDiff {
				return false, fmt.Errorf("diff command produced errors")
			}
			// Fall back to regular diff
			return runExternalCompare(false, errorFile, file1, file2, diffFile)
		}
	}

	// Check diff file size
	fi, err := os.Stat(diffFile)
	if err != nil {
		return false, err
	}
	return fi.Size() == 0, nil
}

func compileIgnorePatterns(patterns []string) []*regexp.Regexp {
	if len(patterns) == 0 {
		return nil
	}
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := jsondiff.CompileIgnorePattern(p)
		if err != nil {
			fmt.Fprintf(os.Stderr, "WARNING: invalid ignoreFields pattern %q: %v\n", p, err)
			continue
		}
		compiled = append(compiled, re)
	}
	return compiled
}

// OutputFilePaths returns the standard output file paths for a test.
func OutputFilePaths(outputDir, jsonFile string) (outputAPIFilename, outputDirName, diffFile, daemonFile, expRspFile string) {
	outputAPIFilename = filepath.Join(outputDir, strings.TrimSuffix(jsonFile, filepath.Ext(jsonFile)))
	outputDirName = filepath.Dir(outputAPIFilename)
	diffFile = outputAPIFilename + "-diff.json"
	daemonFile = outputAPIFilename + "-response.json"
	expRspFile = outputAPIFilename + "-expResponse.json"
	return
}
