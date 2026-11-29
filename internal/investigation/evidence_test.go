package investigation

import "testing"

func TestExtractEvidence(t *testing.T) {
	ids := func(es []EvidenceEntry) (out []int64, roles []string) {
		for _, e := range es {
			out = append(out, e.ID)
			roles = append(roles, e.Role)
		}
		return
	}
	search := ToolCall{Result: `{"matched_total":2,"entries":[{"id":5,"level":"error","service":"api","message":"boom"},{"id":4,"message":"x"}]}`}
	if got, roles := ids(ExtractEvidence(search)); len(got) != 2 || got[0] != 5 || roles[0] != "match" {
		t.Fatalf("search %v %v", got, roles)
	}
	if e := ExtractEvidence(search)[0]; e.Level != "ERROR" || e.Service != "api" || e.Message != "boom" {
		t.Fatalf("fields %+v", e)
	}
	related := ToolCall{Result: `{"anchor":{"id":10,"message":"a"},"before":[{"id":8,"message":"b"},{"id":9,"message":"c"}],"after":[{"id":11,"message":"d"}]}`}
	got, roles := ids(ExtractEvidence(related))
	if len(got) != 4 || got[0] != 8 || got[2] != 10 || roles[2] != "anchor" || roles[3] != "after" {
		t.Fatalf("related %v %v", got, roles)
	}
	detail := ToolCall{Result: `{"id":7,"message":"full","raw_content":"raw","level":"warn"}`}
	if got, roles := ids(ExtractEvidence(detail)); len(got) != 1 || got[0] != 7 || roles[0] != "detail" {
		t.Fatalf("detail %v", got)
	}
	patterns := ToolCall{Result: `{"patterns":[{"pattern":"x <n>","count":3,"latest_example":{"id":12,"message":"x 1"}},{"pattern":"y"}]}`}
	if got, roles := ids(ExtractEvidence(patterns)); len(got) != 1 || got[0] != 12 || roles[0] != "example" {
		t.Fatalf("patterns %v", got)
	}
	for name, c := range map[string]ToolCall{
		"failed":     {Error: "not_found: x", Result: `{"entries":[{"id":1}]}`},
		"no result":  {},
		"truncated":  {Result: `{"truncated":true,"preview":"{\"entries\":[{\"id\":1"}`},
		"frequency":  {Result: `{"total_errors":3,"buckets":[]}`},
		"bad id":     {Result: `{"entries":[{"id":0,"message":"x"},{"id":"7"}]}`},
		"not json":   {Result: `{oops`},
		"not object": {Result: `[1,2]`},
	} {
		if got := ExtractEvidence(c); len(got) != 0 {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
