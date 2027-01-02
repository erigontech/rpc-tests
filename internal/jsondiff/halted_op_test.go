package jsondiff

import (
	"encoding/json"
	"testing"
)

func TestIgnoreHaltedOpCost(t *testing.T) {
	const (
		halted  = `{"pc":0,"op":"PUSH0","cost":0,"ex":null,"sub":null}`
		halted2 = `{"pc":0,"op":"PUSH0","cost":2,"ex":null,"sub":null}`
		done    = `{"pc":0,"op":"PUSH0","cost":0,"ex":{"used":9},"sub":null}`
		done2   = `{"pc":0,"op":"PUSH0","cost":2,"ex":{"used":9},"sub":null}`
	)
	nested := func(op string) string {
		return `{"ops":[{"pc":7,"op":"CALL","cost":9,"ex":{"used":1},"sub":{"ops":[` + op + `]}}]}`
	}
	tests := []struct {
		name      string
		expected  string
		actual    string
		disabled  bool
		wantEqual bool
	}{
		{name: "halted in both", expected: halted, actual: halted2, wantEqual: true},
		{name: "halted in both, in a child frame", expected: nested(halted), actual: nested(halted2), wantEqual: true},
		{name: "option off", expected: halted, actual: halted2, disabled: true},
		{name: "completed in both", expected: done, actual: done2},
		{name: "halted in one", expected: halted, actual: done2},
		{name: "other field of a halted op", expected: halted, actual: `{"pc":0,"op":"ADD","cost":2,"ex":null,"sub":null}`},
		{name: "cost missing in one", expected: halted, actual: `{"pc":0,"op":"PUSH0","ex":null,"sub":null}`},
		{name: "ex missing", expected: `{"pc":0,"cost":0}`, actual: `{"pc":0,"cost":2}`},
		{name: "not an operation", expected: `{"cost":0,"ex":null}`, actual: `{"cost":2,"ex":null}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var expected, actual any
			if err := json.Unmarshal([]byte(tt.expected), &expected); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tt.actual), &actual); err != nil {
				t.Fatal(err)
			}
			opts := &Options{IgnoreHaltedOpCost: !tt.disabled}
			if got := DiffJSON(expected, actual, opts); (len(got) == 0) != tt.wantEqual {
				t.Errorf("DiffJSON: got %v, want equal %v", got, tt.wantEqual)
			}
			if got := DiffString(expected, actual, opts); (got == "") != tt.wantEqual {
				t.Errorf("DiffString: got %q, want equal %v", got, tt.wantEqual)
			}
		})
	}
}
