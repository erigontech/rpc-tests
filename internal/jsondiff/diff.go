package jsondiff

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
)

// DiffType represents the type of difference
type DiffType string

const (
	DiffAdd    DiffType = "add"
	DiffDelete DiffType = "delete"
	DiffUpdate DiffType = "update"
	DiffEqual  DiffType = "equal"
)

// Diff represents a single difference
type Diff struct {
	Type     DiffType
	Path     string
	OldValue any
	NewValue any
}

// Options configures the diff behaviour
type Options struct {
	// Full causes all unchanged values to be included in the output
	Full bool
	// KeepUnchangedValues includes unchanged values in the diff result
	KeepUnchangedValues bool
	// OutputKeys are the keys to include in the output
	OutputKeys []string
	// Sort keys in the output
	Sort bool
	// SortArrays sorts primitive values in arrays before comparing
	SortArrays bool
	// IgnorePatterns excludes volatile or don't-care fields from diff output.
	IgnorePatterns []*regexp.Regexp
	// IgnoreHaltedOpCost skips the cost of a vmTrace operation that halted in both objects:
	// the trace_* specification leaves its value to the implementation.
	IgnoreHaltedOpCost bool
}

// CompileIgnorePattern converts a fixture ignoreFields pattern such as
// "result[*].structLogs[*].error" into a compiled regexp. [*] matches any
// array index; the pattern also matches any sub-paths beneath the given path.
func CompileIgnorePattern(pattern string) (*regexp.Regexp, error) {
	// QuoteMeta escapes dots and brackets; replace the escaped [*] with [\d+]
	re := strings.ReplaceAll(regexp.QuoteMeta(pattern), `\[\*\]`, `\[\d+\]`)
	return regexp.Compile(`^` + re + `([\.\[].*)?$`)
}

func shouldIgnore(path string, opts *Options) bool {
	if len(opts.IgnorePatterns) == 0 {
		return false
	}
	for _, re := range opts.IgnorePatterns {
		if re.MatchString(path) {
			return true
		}
	}
	return false
}

// isHaltedOpCost reports whether key is the cost of a vmTrace operation that halted in both objects.
func isHaltedOpCost(key string, op1, op2 map[string]any) bool {
	return key == "cost" && isHaltedOp(op1) && isHaltedOp(op2)
}

// isHaltedOp reports whether obj is a vmTrace operation with a cost and without effects.
func isHaltedOp(obj map[string]any) bool {
	_, hasPc := obj["pc"]
	_, hasCost := obj["cost"]
	ex, hasEx := obj["ex"]
	return hasPc && hasCost && hasEx && ex == nil
}

// DiffJSON computes the difference between two JSON objects
func DiffJSON(obj1, obj2 any, opts *Options) map[string]any {
	if opts == nil {
		opts = &Options{}
	}

	result := make(map[string]any)
	diff(obj1, obj2, "", result, opts)

	return result
}

// DiffString returns a human-readable string representation of differences
func DiffString(obj1, obj2 any, opts *Options) string {
	if opts == nil {
		opts = &Options{}
	}

	diffs := collectDiffs(obj1, obj2, "", opts)

	var sb strings.Builder
	for _, d := range diffs {
		switch d.Type {
		case DiffAdd:
			sb.WriteString(fmt.Sprintf("+ %s: %v\n", d.Path, formatValue(d.NewValue)))
		case DiffDelete:
			sb.WriteString(fmt.Sprintf("- %s: %v\n", d.Path, formatValue(d.OldValue)))
		case DiffUpdate:
			sb.WriteString(fmt.Sprintf("~ %s: %v -> %v\n", d.Path, formatValue(d.OldValue), formatValue(d.NewValue)))
		case DiffEqual:
			if opts.Full {
				sb.WriteString(fmt.Sprintf("  %s: %v\n", d.Path, formatValue(d.NewValue)))
			}
		}
	}

	return sb.String()
}

// ColoredString returns a colored diff string (for terminal output)
func ColoredString(obj1, obj2 any, opts *Options) string {
	if opts == nil {
		opts = &Options{}
	}

	diffs := collectDiffs(obj1, obj2, "", opts)

	const (
		colorReset  = "\033[0m"
		colorRed    = "\033[31m"
		colorGreen  = "\033[32m"
		colorYellow = "\033[33m"
	)

	var sb strings.Builder
	for _, d := range diffs {
		switch d.Type {
		case DiffAdd:
			sb.WriteString(fmt.Sprintf("%s+ %s: %v%s\n", colorGreen, d.Path, formatValue(d.NewValue), colorReset))
		case DiffDelete:
			sb.WriteString(fmt.Sprintf("%s- %s: %v%s\n", colorRed, d.Path, formatValue(d.OldValue), colorReset))
		case DiffUpdate:
			sb.WriteString(fmt.Sprintf("%s~ %s: %v -> %v%s\n", colorYellow, d.Path, formatValue(d.OldValue), formatValue(d.NewValue), colorReset))
		case DiffEqual:
			if opts.Full {
				sb.WriteString(fmt.Sprintf("  %s: %v\n", d.Path, formatValue(d.NewValue)))
			}
		}
	}

	return sb.String()
}

func diff(obj1, obj2 any, path string, result map[string]any, opts *Options) {
	if shouldIgnore(path, opts) {
		return
	}
	// Handle nil cases
	if obj1 == nil && obj2 == nil {
		if opts.KeepUnchangedValues {
			result[path] = map[string]any{"__old": obj1, "__new": obj2}
		}
		return
	}

	if obj1 == nil {
		result[path] = map[string]any{"__old": obj1, "__new": obj2}
		return
	}

	if obj2 == nil {
		result[path] = map[string]any{"__old": obj1, "__new": obj2}
		return
	}

	v1 := reflect.ValueOf(obj1)
	v2 := reflect.ValueOf(obj2)

	// If types are different, mark as changed
	if v1.Kind() != v2.Kind() {
		result[path] = map[string]any{"__old": obj1, "__new": obj2}
		return
	}

	switch v1.Kind() {
	case reflect.Map:
		diffMaps(obj1, obj2, path, result, opts)
	case reflect.Slice, reflect.Array:
		diffArrays(obj1, obj2, path, result, opts)
	default:
		if !reflect.DeepEqual(obj1, obj2) {
			result[path] = map[string]any{"__old": obj1, "__new": obj2}
		} else if opts.KeepUnchangedValues {
			result[path] = map[string]any{"__old": obj1, "__new": obj2}
		}
	}
}

func diffMaps(obj1, obj2 any, path string, result map[string]any, opts *Options) {
	m1, ok1 := obj1.(map[string]any)
	m2, ok2 := obj2.(map[string]any)

	if !ok1 || !ok2 {
		result[path] = map[string]any{"__old": obj1, "__new": obj2}
		return
	}

	// Collect all keys
	allKeys := make(map[string]bool)
	for k := range m1 {
		allKeys[k] = true
	}
	for k := range m2 {
		allKeys[k] = true
	}

	keys := make([]string, 0, len(allKeys))
	for k := range allKeys {
		keys = append(keys, k)
	}

	if opts.Sort {
		sort.Strings(keys)
	}

	for _, key := range keys {
		if opts.IgnoreHaltedOpCost && isHaltedOpCost(key, m1, m2) {
			continue
		}
		v1, exists1 := m1[key]
		v2, exists2 := m2[key]

		newPath := key
		if path != "" {
			newPath = path + "." + key
		}

		if !exists1 {
			if !shouldIgnore(newPath, opts) {
				result[newPath] = map[string]any{"__new": v2}
			}
		} else if !exists2 {
			if !shouldIgnore(newPath, opts) {
				result[newPath] = map[string]any{"__old": v1}
			}
		} else {
			diff(v1, v2, newPath, result, opts)
		}
	}
}

func diffArrays(obj1, obj2 any, path string, result map[string]any, opts *Options) {
	v1 := reflect.ValueOf(obj1)
	v2 := reflect.ValueOf(obj2)

	// Sort arrays if required
	if opts.SortArrays {
		s1, s2 := sortForCompare(obj1, obj2, path, opts)
		v1 = reflect.ValueOf(s1)
		v2 = reflect.ValueOf(s2)
	}

	len1 := v1.Len()
	len2 := v2.Len()

	maxLen := max(len1, len2)

	for i := range maxLen {
		newPath := fmt.Sprintf("%s[%d]", path, i)

		if i >= len1 {
			result[newPath] = map[string]any{"__new": v2.Index(i).Interface()}
		} else if i >= len2 {
			result[newPath] = map[string]any{"__old": v1.Index(i).Interface()}
		} else {
			diff(v1.Index(i).Interface(), v2.Index(i).Interface(), newPath, result, opts)
		}
	}
}

func collectDiffs(obj1, obj2 any, path string, opts *Options) []Diff {
	var diffs []Diff
	collectDiffsRec(obj1, obj2, path, &diffs, opts)
	return diffs
}

func collectDiffsRec(obj1, obj2 any, path string, diffs *[]Diff, opts *Options) {
	if shouldIgnore(path, opts) {
		return
	}
	if obj1 == nil && obj2 == nil {
		*diffs = append(*diffs, Diff{Type: DiffEqual, Path: path, NewValue: obj2})
		return
	}

	if obj1 == nil {
		*diffs = append(*diffs, Diff{Type: DiffAdd, Path: path, NewValue: obj2})
		return
	}

	if obj2 == nil {
		*diffs = append(*diffs, Diff{Type: DiffDelete, Path: path, OldValue: obj1})
		return
	}

	v1 := reflect.ValueOf(obj1)
	v2 := reflect.ValueOf(obj2)

	if v1.Kind() != v2.Kind() {
		*diffs = append(*diffs, Diff{Type: DiffUpdate, Path: path, OldValue: obj1, NewValue: obj2})
		return
	}

	switch v1.Kind() {
	case reflect.Map:
		collectMapDiffs(obj1, obj2, path, diffs, opts)
	case reflect.Slice, reflect.Array:
		collectArrayDiffs(obj1, obj2, path, diffs, opts)
	default:
		if !reflect.DeepEqual(obj1, obj2) {
			*diffs = append(*diffs, Diff{Type: DiffUpdate, Path: path, OldValue: obj1, NewValue: obj2})
		} else {
			*diffs = append(*diffs, Diff{Type: DiffEqual, Path: path, NewValue: obj2})
		}
	}
}

func collectMapDiffs(obj1, obj2 any, path string, diffs *[]Diff, opts *Options) {
	m1, ok1 := obj1.(map[string]any)
	m2, ok2 := obj2.(map[string]any)

	if !ok1 || !ok2 {
		*diffs = append(*diffs, Diff{Type: DiffUpdate, Path: path, OldValue: obj1, NewValue: obj2})
		return
	}

	allKeys := make(map[string]bool)
	for k := range m1 {
		allKeys[k] = true
	}
	for k := range m2 {
		allKeys[k] = true
	}

	keys := make([]string, 0, len(allKeys))
	for k := range allKeys {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		if opts.IgnoreHaltedOpCost && isHaltedOpCost(key, m1, m2) {
			continue
		}
		v1, exists1 := m1[key]
		v2, exists2 := m2[key]

		newPath := key
		if path != "" {
			newPath = path + "." + key
		}

		if !exists1 {
			if !shouldIgnore(newPath, opts) {
				*diffs = append(*diffs, Diff{Type: DiffAdd, Path: newPath, NewValue: v2})
			}
		} else if !exists2 {
			if !shouldIgnore(newPath, opts) {
				*diffs = append(*diffs, Diff{Type: DiffDelete, Path: newPath, OldValue: v1})
			}
		} else {
			collectDiffsRec(v1, v2, newPath, diffs, opts)
		}
	}
}

// lcsLimit is the maximum array length for which LCS-based alignment is used
// for unsorted arrays. Arrays larger than this fall back to index-based comparison.
// Sorted arrays always use merge-join alignment (O(m+n)) regardless of size.
const lcsLimit = 200

// arrayOp is one step in an LCS edit script.
type arrayOp struct {
	kind byte // 'k'=keep, 'i'=insert (in arr2), 'd'=delete (from arr1)
	i1   int  // index in arr1 (-1 for insertions)
	i2   int  // index in arr2 (-1 for deletions)
}

// mergeAlignment computes an alignment for two pre-sorted string slices in O(m+n).
// Both slices must be in the same sorted order; results are undefined otherwise.
func mergeAlignment(keys1, keys2 []string) []arrayOp {
	var ops []arrayOp
	i, j := 0, 0
	for i < len(keys1) || j < len(keys2) {
		switch {
		case i < len(keys1) && j < len(keys2) && keys1[i] == keys2[j]:
			ops = append(ops, arrayOp{'k', i, j})
			i++
			j++
		case j >= len(keys2) || (i < len(keys1) && keys1[i] < keys2[j]):
			ops = append(ops, arrayOp{'d', i, -1})
			i++
		default:
			ops = append(ops, arrayOp{'i', -1, j})
			j++
		}
	}
	return ops
}

// lcsAlignment computes a minimum-edit-distance alignment of two string slices
// using the LCS DP algorithm and returns the edit script in forward order.
func lcsAlignment(keys1, keys2 []string) []arrayOp {
	m, n := len(keys1), len(keys2)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := 1; i <= m; i++ {
		for j := 1; j <= n; j++ {
			if keys1[i-1] == keys2[j-1] {
				dp[i][j] = dp[i-1][j-1] + 1
			} else if dp[i-1][j] >= dp[i][j-1] {
				dp[i][j] = dp[i-1][j]
			} else {
				dp[i][j] = dp[i][j-1]
			}
		}
	}
	var ops []arrayOp
	i, j := m, n
	for i > 0 || j > 0 {
		if i > 0 && j > 0 && keys1[i-1] == keys2[j-1] {
			ops = append(ops, arrayOp{'k', i - 1, j - 1})
			i--
			j--
		} else if j > 0 && (i == 0 || dp[i][j-1] >= dp[i-1][j]) {
			ops = append(ops, arrayOp{'i', -1, j - 1})
			j--
		} else {
			ops = append(ops, arrayOp{'d', i - 1, -1})
			i--
		}
	}
	for k, l := 0, len(ops)-1; k < l; k, l = k+1, l-1 {
		ops[k], ops[l] = ops[l], ops[k]
	}
	return ops
}

func collectArrayDiffs(obj1, obj2 any, path string, diffs *[]Diff, opts *Options) {
	if opts.SortArrays {
		s1, s2 := sortArray(obj1, path, opts), sortArray(obj2, path, opts)
		// Arrays of different lengths are aligned by mergeAlignment below, which
		// needs its input sorted; equal lengths are compared by index, so keep the
		// sorted order only when it is a pure permutation.
		if reflect.ValueOf(s1).Len() != reflect.ValueOf(s2).Len() || samePermutation(s1, s2, path, opts) {
			obj1, obj2 = s1, s2
		}
	}

	v1 := reflect.ValueOf(obj1)
	v2 := reflect.ValueOf(obj2)

	len1 := v1.Len()
	len2 := v2.Len()

	// Use alignment when arrays differ in length to detect insertions/deletions
	// rather than producing cascading mismatches at every index.
	// For sorted arrays use merge-join O(m+n); for unsorted arrays use LCS O(m*n)
	// capped at lcsLimit to bound memory.
	if len1 != len2 && (opts.SortArrays || (len1 <= lcsLimit && len2 <= lcsLimit)) {
		elemPath := fmt.Sprintf("%s[0]", path)
		keys1 := make([]string, len1)
		keys2 := make([]string, len2)
		for i := range len1 {
			keys1[i] = objectSortKey(v1.Index(i).Interface(), elemPath, opts)
		}
		for i := range len2 {
			keys2[i] = objectSortKey(v2.Index(i).Interface(), elemPath, opts)
		}
		var ops []arrayOp
		if opts.SortArrays {
			ops = mergeAlignment(keys1, keys2)
		} else {
			ops = lcsAlignment(keys1, keys2)
		}
		outIdx := 0
		for _, op := range ops {
			switch op.kind {
			case 'k':
				outIdx++
			case 'i':
				newPath := fmt.Sprintf("%s[%d]", path, outIdx)
				*diffs = append(*diffs, Diff{Type: DiffAdd, Path: newPath, NewValue: v2.Index(op.i2).Interface()})
				outIdx++
			case 'd':
				newPath := fmt.Sprintf("%s[%d]", path, op.i1)
				*diffs = append(*diffs, Diff{Type: DiffDelete, Path: newPath, OldValue: v1.Index(op.i1).Interface()})
			}
		}
		return
	}

	maxLen := max(len1, len2)

	for i := range maxLen {
		newPath := fmt.Sprintf("%s[%d]", path, i)

		if i >= len1 {
			*diffs = append(*diffs, Diff{Type: DiffAdd, Path: newPath, NewValue: v2.Index(i).Interface()})
		} else if i >= len2 {
			*diffs = append(*diffs, Diff{Type: DiffDelete, Path: newPath, OldValue: v1.Index(i).Interface()})
		} else {
			collectDiffsRec(v1.Index(i).Interface(), v2.Index(i).Interface(), newPath, diffs, opts)
		}
	}
}

// maxObjectSortSize is the maximum number of elements for which object arrays
// are sorted. Larger arrays (e.g. structLogs) are left in their original order
// to avoid unbounded marshalling time.
const maxObjectSortSize = 1000

// sortArray sorts arrays for order-independent comparison.
// Primitive arrays are sorted by value. Object/nested arrays up to
// maxObjectSortSize elements are sorted by pre-computed JSON keys with ignored
// fields stripped; larger arrays are returned unsorted.

// sortForCompare returns the two arrays sorted only when one is a permutation of
// the other. sortArray keys on element content, so each side is permuted by its
// own values: on arrays that genuinely differ this pairs unrelated elements and
// every following index mismatches. Falling back to the original order keeps the
// comparison positional, which is what the caller can act on.
func sortForCompare(obj1, obj2 any, path string, opts *Options) (any, any) {
	s1, s2 := sortArray(obj1, path, opts), sortArray(obj2, path, opts)
	if samePermutation(s1, s2, path, opts) {
		return s1, s2
	}
	return obj1, obj2
}

// samePermutation reports whether two already-sorted arrays hold the same elements.
// Elements are compared on a key that ignores the ordering of nested arrays, so an
// access list whose entries and storage keys are both shuffled still matches.
func samePermutation(arr1, arr2 any, path string, opts *Options) bool {
	v1, v2 := reflect.ValueOf(arr1), reflect.ValueOf(arr2)
	if !isArrayKind(v1.Kind()) || !isArrayKind(v2.Kind()) || v1.Len() != v2.Len() {
		return false
	}
	elemPath := fmt.Sprintf("%s[0]", path)
	for i := range v1.Len() {
		if orderInsensitiveKey(v1.Index(i).Interface(), elemPath, opts) != orderInsensitiveKey(v2.Index(i).Interface(), elemPath, opts) {
			return false
		}
	}
	return true
}

func isArrayKind(k reflect.Kind) bool {
	return k == reflect.Slice || k == reflect.Array
}

// orderInsensitiveKey is objectSortKey with every nested array sorted first.
func orderInsensitiveKey(elem any, elemPath string, opts *Options) string {
	b, _ := json.Marshal(deepSorted(elem, elemPath, opts))
	return string(b)
}

func deepSorted(v any, path string, opts *Options) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			fieldPath := path + "." + k
			if shouldIgnore(fieldPath, opts) {
				continue
			}
			out[k] = deepSorted(val, fieldPath, opts)
		}
		return out
	case []any:
		elemPath := fmt.Sprintf("%s[0]", path)
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = deepSorted(val, elemPath, opts)
		}
		sort.Slice(out, func(i, j int) bool {
			bi, _ := json.Marshal(out[i])
			bj, _ := json.Marshal(out[j])
			return string(bi) < string(bj)
		})
		return out
	default:
		return v
	}
}

func sortArray(arr any, path string, opts *Options) any {
	v := reflect.ValueOf(arr)
	if v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		return arr
	}
	n := v.Len()
	if n == 0 {
		return arr
	}

	if isPrimitive(v.Index(0).Interface()) {
		slice := make([]any, n)
		for i := range n {
			slice[i] = v.Index(i).Interface()
		}
		sort.Slice(slice, func(i, j int) bool {
			return comparePrimitives(slice[i], slice[j]) < 0
		})
		return slice
	}

	if n > maxObjectSortSize {
		return arr
	}

	// Pre-compute one JSON key per element (with ignored fields stripped so they
	// don't affect sort order) then sort by key.
	elemPath := fmt.Sprintf("%s[0]", path)
	type entry struct {
		key string
		val any
	}
	entries := make([]entry, n)
	for i := range n {
		elem := v.Index(i).Interface()
		entries[i] = entry{objectSortKey(elem, elemPath, opts), elem}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].key < entries[j].key
	})
	result := make([]any, n)
	for i, e := range entries {
		result[i] = e.val
	}
	return result
}

// objectSortKey returns a JSON sort key for elem with top-level ignored fields stripped.
func objectSortKey(elem any, elemPath string, opts *Options) string {
	if m, ok := elem.(map[string]any); ok && opts != nil && len(opts.IgnorePatterns) > 0 {
		filtered := make(map[string]any, len(m))
		for k, v := range m {
			if !shouldIgnore(elemPath+"."+k, opts) {
				filtered[k] = v
			}
		}
		b, _ := json.Marshal(filtered)
		return string(b)
	}
	b, _ := json.Marshal(elem)
	return string(b)
}

func isPrimitive(v any) bool {
	if v == nil {
		return true
	}

	switch v.(type) {
	case bool, string, int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64:
		return true
	default:
		return false
	}
}

func comparePrimitives(a, b any) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return -1
	}
	if b == nil {
		return 1
	}

	// Compare by type first
	typeA := fmt.Sprintf("%T", a)
	typeB := fmt.Sprintf("%T", b)

	if typeA != typeB {
		return strings.Compare(typeA, typeB)
	}

	// Compare by value
	switch v := a.(type) {
	case bool:
		if v == b.(bool) {
			return 0
		}
		if v {
			return 1
		}
		return -1
	case string:
		return strings.Compare(v, b.(string))
	case int:
		bv := b.(int)
		if v < bv {
			return -1
		} else if v > bv {
			return 1
		}
		return 0
	case int64:
		bv := b.(int64)
		if v < bv {
			return -1
		} else if v > bv {
			return 1
		}
		return 0
	case float64:
		bv := b.(float64)
		if v < bv {
			return -1
		} else if v > bv {
			return 1
		}
		return 0
	default:
		// Fallback to string comparison
		return strings.Compare(fmt.Sprintf("%v", a), fmt.Sprintf("%v", b))
	}
}

func formatValue(v any) string {
	if v == nil {
		return "null"
	}

	switch val := v.(type) {
	case string:
		return fmt.Sprintf(`"%s"`, val)
	case map[string]any, []any:
		b, _ := json.Marshal(val)
		return string(b)
	default:
		return fmt.Sprintf("%v", val)
	}
}
