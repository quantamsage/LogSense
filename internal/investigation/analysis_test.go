package investigation

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"logsense/internal/ai"
)

func TestParseSections(t *testing.T) {
	secs := ParseSections("intro line\n## Summary\nIt broke.\n\n### Likely Root Cause:\nPool.\n**Confidence**\nLow - thin.\n# Something else\nx")
	if len(secs) != 5 {
		t.Fatalf("%+v", secs)
	}
	if secs[0].Key != "" || secs[0].Body != "intro line" || secs[1].Key != "summary" || secs[1].Body != "It broke." ||
		secs[2].Key != "root_cause" || secs[3].Key != "confidence" || secs[4].Key != "" || secs[4].Title != "Something else" {
		t.Fatalf("%+v", secs)
	}
}

func TestCitedLogIDs(t *testing.T) {
	got := CitedLogIDs("see [log:12], [log: 7] and [log:12] again; log #99, log entry #5, LOG ID #6, log_id=8; not request_id=req-1264 or 5000ms or #3")
	if fmt.Sprint(got) != "[12 7 99 5 6 8]" {
		t.Fatalf("got %v", got)
	}
}

func TestCitationVerification(t *testing.T) {
	e := newEnv(t)
	var bID int64
	bID = lastLogID(t, e)
	final := fmt.Sprintf(`## Summary
Payment errors [log:100].

## Observations
- Timeout before the 500 [log:341]. Also log #5 (never retrieved).

## Evidence
- [log:100], [log:341], [log:424242] (invented), [log:%d] (another user's entry)

## Likely root cause
Pool exhaustion.

## Confidence
Moderate - inferred.

## Recommended actions
1. Check the pool.`, bID)
	p := &scripted{steps: []func(ai.Request) (ai.Response, error){
		toolUse("get_related_events", `{"log_id":100,"limit":6}`),
		answer(final),
	}}
	o := e.engine(p, 5).Run(context.Background(), e.userA, 1, "q?", &memRecorder{})
	if o.Status != StatusCompleted {
		t.Fatalf("%+v", o)
	}
	want := map[int64]CitationStatus{100: CitationVerified, 341: CitationVerified, 5: CitationNotRetrieved, 424242: CitationUnknown, bID: CitationUnknown}
	if len(o.Meta.Citations) != len(want) {
		t.Fatalf("citations %+v", o.Meta.Citations)
	}
	for _, c := range o.Meta.Citations {
		if want[c.LogID] != c.Status {
			t.Errorf("log %d: %s, want %s", c.LogID, c.Status, want[c.LogID])
		}
	}
	if len(o.Meta.Flagged()) != 3 || o.Meta.Confidence != "medium" || len(o.Meta.MissingSections) != 0 {
		t.Fatalf("meta %+v", o.Meta)
	}
	joined := strings.Join(o.Meta.Warnings, " ")
	if !strings.Contains(joined, "do not exist") || !strings.Contains(joined, "were not retrieved") {
		t.Fatalf("warnings %v", o.Meta.Warnings)
	}

	// No citations and missing sections are flagged too.
	p = &scripted{steps: []func(ai.Request) (ai.Response, error){answer("Everything is probably fine.")}}
	o = e.engine(p, 5).Run(context.Background(), e.userA, 1, "q?", nil)
	if len(o.Meta.MissingSections) != 6 || !strings.Contains(strings.Join(o.Meta.Warnings, " "), "cites no log entries") {
		t.Fatalf("uncited: %+v", o.Meta)
	}
}

// TestAPIKeyNeverRecorded runs a full investigation through the real
// Anthropic client against a local stub and checks the key appears only in
// the x-api-key header: never in request bodies, the stored investigation,
// the trace, or error messages.
func TestAPIKeyNeverRecorded(t *testing.T) {
	const key = "sk-ant-api03-NEVER-STORE-THIS-KEY"
	e := newEnv(t)
	var mu sync.Mutex
	var bodies []string
	turn := 0
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		bodies = append(bodies, string(body))
		if r.Header.Get("x-api-key") != key {
			w.WriteHeader(401)
			return
		}
		turn++
		switch turn {
		case 1:
			io.WriteString(w, `{"type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"tool_use",
				"content":[{"type":"tool_use","id":"tu1","name":"search_logs","input":{"query":"timeout","limit":3}},
				{"type":"tool_use","id":"tu2","name":"get_log_details","input":{"log_id":341}}]}`)
		default:
			io.WriteString(w, `{"type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"end_turn",
				"content":[{"type":"text","text":"## Summary\nTimeouts [log:341]."}]}`)
		}
	}))
	defer stub.Close()
	provider, err := ai.NewAnthropic(ai.AnthropicConfig{APIKey: key, Model: "claude-opus-5-5", MaxTokens: 2048, BaseURL: stub.URL})
	if err != nil {
		t.Fatal(err)
	}
	engine := e.engine(provider, 5)
	ctx := context.Background()
	id, turnID, err := e.sql.Create(ctx, e.userA, "Why timeouts?", engine.ModelName(), sampleClock)
	if err != nil {
		t.Fatal(err)
	}
	o := engine.RunTurn(ctx, TurnInput{UserID: e.userA, InvestigationID: id, TurnID: turnID, Question: "Why timeouts?"}, e.sql)
	if err := e.sql.Finish(ctx, id, turnID, o, sampleClock); err != nil {
		t.Fatal(err)
	}
	if o.Status != StatusCompleted || len(o.Meta.Flagged()) != 0 {
		t.Fatalf("%+v", o)
	}
	for _, b := range bodies {
		if strings.Contains(b, key) {
			t.Fatal("API key in a request body")
		}
	}
	if len(bodies) != 2 || !strings.Contains(bodies[1], `"tool_use_id":"tu2"`) {
		t.Fatalf("requests: %d", len(bodies))
	}
	// Scan every stored text column.
	dump := dumpTables(t, e.sql.db, "investigations", "investigation_tool_calls")
	if strings.Contains(dump, key) || strings.Contains(dump, "NEVER-STORE") {
		t.Fatal("API key stored in the database")
	}
	if !strings.Contains(dump, "search_logs") {
		t.Fatal("dump incomplete")
	}

	// A provider error that echoes the key is redacted before storage.
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"bad key `+key+`"}}`)
	}))
	defer echo.Close()
	provider, _ = ai.NewAnthropic(ai.AnthropicConfig{APIKey: key, Model: "m", MaxTokens: 2048, BaseURL: echo.URL})
	o = e.engine(provider, 5).Run(ctx, e.userA, id, "q", nil)
	if o.Status != StatusFailed || strings.Contains(o.Error, key) {
		t.Fatalf("error outcome %+v", o)
	}
}

func dumpTables(t *testing.T, db *sql.DB, tables ...string) string {
	var b strings.Builder
	for _, table := range tables {
		rows, err := db.Query(`SELECT * FROM ` + table)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			rows.Scan(ptrs...)
			raw, _ := json.Marshal(vals)
			b.Write(raw)
			for _, v := range vals {
				fmt.Fprintf(&b, "%s", v)
			}
		}
		rows.Close()
	}
	return b.String()
}

func TestMissingEvidenceLevelsWarn(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		text string
		warn bool
	}{
		{"## Observations\n- errors happened\n\n## Likely root cause\nThe database.", true},
		{"## Observations\n- [Confirmed] errors happened\n\n## Likely root cause\n[Possible] The database.", false},
		{"## Summary\nNothing to see.", false},
	} {
		p := &scripted{steps: []func(ai.Request) (ai.Response, error){answer(tc.text)}}
		o := e.engine(p, 3).Run(context.Background(), e.userA, 1, "q?", nil)
		warned := strings.Contains(strings.Join(o.Meta.Warnings, " "), "evidence levels")
		if warned != tc.warn {
			t.Errorf("%q: warned=%v %v", tc.text, warned, o.Meta.Warnings)
		}
	}
}
