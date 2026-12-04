package core

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// meterRead passes body through a meter in one-byte reads and returns what came out and what was
// recorded.
func meterRead(t *testing.T, kind, contentType, body string) (string, usage, bool, int) {
	t.Helper()
	var got usage
	var ok bool
	calls := 0
	var r io.Reader = strings.NewReader(body)
	if len(body) < 1<<16 {
		r = iotest.OneByteReader(r) // every line split across reads; a large body in the reader's own chunks
	}
	m := newMeter(kind, contentType, io.NopCloser(r), func(u usage, k bool) {
		got, ok = u, k
		calls++
	})
	out, err := io.ReadAll(m)
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	return string(out), got, ok, calls
}

// The shapes recorded in proof S5 d: message_start carries the model and the cache split of the
// first iteration, the last message_delta the totals.
const anthropicStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","model":"claude-haiku-5-5","usage":{"input_tokens":3,"cache_creation_input_tokens":2000,"cache_read_input_tokens":34856,"cache_creation":{"ephemeral_5m_input_tokens":500,"ephemeral_1h_input_tokens":1500},"output_tokens":1}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":4,"cache_creation_input_tokens":2400,"cache_read_input_tokens":34856,"output_tokens":8,"iterations":[{"input_tokens":3},{"input_tokens":1}]}}

event: message_stop
data: {"type":"message_stop"}

`

func TestMeterAnthropicStream(t *testing.T) {
	out, u, ok, calls := meterRead(t, kindClaude, "text/event-stream; charset=utf-8", anthropicStream)
	if out != anthropicStream || calls != 1 || !ok {
		t.Fatalf("calls %d ok %v", calls, ok)
	}
	// cache-write from the last message_delta (2400), of it the 1 hour part from message_start.
	want := usage{Model: "claude-haiku-5-5", Input: 4, Output: 8, CacheRead: 34856, CacheWrite5m: 900, CacheWrite1h: 1500}
	if u != want {
		t.Fatalf("got %+v, want %+v", u, want)
	}
	// Without the iterations array, and a delta that names output only: the rest from message_start.
	plain := strings.Replace(anthropicStream, `"input_tokens":4,"cache_creation_input_tokens":2400,"cache_read_input_tokens":34856,"output_tokens":8,"iterations":[{"input_tokens":3},{"input_tokens":1}]`, `"output_tokens":12`, 1)
	_, u, ok, _ = meterRead(t, kindClaude, "text/event-stream", plain)
	if want := (usage{Model: "claude-haiku-5-5", Input: 3, Output: 12, CacheRead: 34856, CacheWrite5m: 500, CacheWrite1h: 1500}); !ok || u != want {
		t.Fatalf("got %+v, want %+v", u, want)
	}
}

func TestMeterAnthropicJSON(t *testing.T) {
	body := `{"id":"msg_1","type":"message","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":70,"cache_creation":{"ephemeral_5m_input_tokens":40,"ephemeral_1h_input_tokens":30}}}`
	_, u, ok, _ := meterRead(t, kindClaude, "application/json", body)
	if want := (usage{Model: "claude-opus-5-5", Input: 10, Output: 20, CacheRead: 30, CacheWrite5m: 40, CacheWrite1h: 30}); !ok || u != want {
		t.Fatalf("got %+v, want %+v", u, want)
	}
	// Without the split, every write is a 5 minute one.
	body = `{"model":"claude-opus-5-5","usage":{"input_tokens":1,"output_tokens":2,"cache_creation_input_tokens":7}}`
	if _, u, ok, _ = meterRead(t, kindClaude, "application/json", body); !ok || u.CacheWrite5m != 7 || u.CacheWrite1h != 0 {
		t.Fatalf("got %+v", u)
	}
}

func TestMeterStreamCutAfterStart(t *testing.T) {
	cut := anthropicStream[:strings.Index(anthropicStream, "event: content_block_delta")]
	_, u, ok, _ := meterRead(t, kindClaude, "text/event-stream", cut)
	if want := (usage{Model: "claude-haiku-5-5", Input: 3, Output: 0, CacheRead: 34856, CacheWrite5m: 500, CacheWrite1h: 1500, partial: true}); !ok || u != want {
		t.Fatalf("a stream cut after message_start records its counts with an output of 0: %+v %v", u, ok)
	}
}

const openaiStream = `event: response.created
data: {"type":"response.created","response":{"model":"gpt-5.5","usage":null}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"hi"}

event: response.completed
data: {"type":"response.completed","response":{"model":"gpt-5.5-2026-11-01","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":600,"cache_write_tokens":300,"cache_write_tokens_details":{"ttl_30m_tokens":100,"ttl_12h_tokens":200}},"output_tokens":50}}}

`

func TestMeterOpenAIStream(t *testing.T) {
	out, u, ok, _ := meterRead(t, kindCodex, "text/event-stream", openaiStream)
	// Ordinary input is input_tokens less the reads and the writes (OpenAI's prompt-caching guide).
	if want := (usage{Model: "gpt-5.5-2026-11-01", Input: 100, Output: 50, CacheRead: 600, CacheWrite30m: 100, CacheWrite12h: 200}); out != openaiStream || !ok || u != want {
		t.Fatalf("got %+v %v", u, ok)
	}
	// response.completed carries the whole response: one far above 1 MiB is still read.
	big := "data: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-6.2-sol\",\"output\":[{\"encrypted_content\":\"" +
		strings.Repeat("e", 3<<20) + "\"}],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n"
	if _, u, ok, _ := meterRead(t, kindCodex, "text/event-stream", big); !ok || u.Output != 5 {
		t.Fatalf("a 3 MiB response.completed: %+v %v", u, ok)
	}
}

func TestMeterOpenAIJSON(t *testing.T) {
	body := `{"id":"resp_1","model":"gpt-4.1-2025-04-14","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":7}}`
	if _, u, ok, _ := meterRead(t, kindCodex, "application/json", body); !ok || u != (usage{Model: "gpt-4.1-2025-04-14", Input: 60, Output: 7, CacheRead: 40}) {
		t.Fatalf("got %+v %v", u, ok)
	}
	// The guide's own example; a write the TTL split leaves out counts as a 12 hour one.
	body = `{"model":"gpt-6.2-sol","usage":{"input_tokens":12000,"input_tokens_details":{"cached_tokens":4000,"cache_write_tokens":7500,"cache_write_tokens_details":{"ttl_30m_tokens":3000,"ttl_12h_tokens":4000}},"output_tokens":9}}`
	if _, u, ok, _ := meterRead(t, kindCodex, "application/json", body); !ok || u != (usage{Model: "gpt-6.2-sol", Input: 500, Output: 9, CacheRead: 4000, CacheWrite30m: 3000, CacheWrite12h: 4500}) {
		t.Fatalf("got %+v %v", u, ok)
	}
}

func TestMeterLeavesTheBodyUntouched(t *testing.T) {
	long := "data: " + strings.Repeat("x", meterLineMax+10) + "\n\n" + anthropicStream
	for _, body := range []string{anthropicStream, openaiStream, long, "no newline at the end", ""} {
		out, _, _, calls := meterRead(t, kindClaude, "text/event-stream", body)
		if out != body || calls != 1 {
			t.Errorf("body changed (%d bytes in, %d out) or recorded %d times", len(body), len(out), calls)
		}
	}
	// A line above 1 MiB is skipped; the events after it are still read.
	if _, u, ok, _ := meterRead(t, kindClaude, "text/event-stream", long); !ok || u.Output != 8 {
		t.Errorf("after a long line: %+v %v", u, ok)
	}
}

func TestMeterSkipsWhatItCannotRead(t *testing.T) {
	for name, tc := range map[string]struct{ kind, ct, body string }{
		"no usage":             {kindClaude, "application/json", `{"model":"claude-opus-5-5"}`},
		"not json":             {kindClaude, "application/json", `<html>`},
		"empty model":          {kindClaude, "application/json", `{"model":"","usage":{"input_tokens":1}}`},
		"model of 201 bytes":   {kindClaude, "application/json", `{"model":"` + strings.Repeat("m", 201) + `","usage":{"input_tokens":1}}`},
		"stream without start": {kindClaude, "text/event-stream", "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":3}}\n\n"},
		"openai without model": {kindCodex, "text/event-stream", "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1}}}\n\n"},
		"json above 16 MiB":    {kindClaude, "application/json", `{"model":"claude-opus-5-5","usage":{"input_tokens":1},"pad":"` + strings.Repeat("p", meterJSONMax) + `"}`},
	} {
		if _, _, ok, calls := meterRead(t, tc.kind, tc.ct, tc.body); ok || calls != 1 {
			t.Errorf("%s: recorded as readable (%d calls)", name, calls)
		}
	}
}

func TestEmbeddedPricesLoad(t *testing.T) {
	p, err := loadPriceFile("")
	if err != nil {
		t.Fatal(err)
	}
	if p.AsOf == "" || len(p.Anthropic) < 10 || len(p.OpenAI) < 10 {
		t.Fatalf("table %s: %d anthropic, %d openai rows", p.AsOf, len(p.Anthropic), len(p.OpenAI))
	}
	for vendor, rows := range map[string]map[string]price{"anthropic": p.Anthropic, "openai": p.OpenAI} {
		for id, r := range rows {
			if r.Input <= 0 || r.Output <= 0 || r.cacheRead() <= 0 || vendor == "anthropic" && (r.CacheWrite5m <= 0 || r.CacheWrite1h <= 0) {
				t.Errorf("%s %s has a price of 0: %+v", vendor, id, r)
			}
		}
	}
}

const fixturePrices = `{"asOf":"test","anthropic":{
  "claude-sonnet-4-5":{"input":3,"output":15,"cacheRead":0.3,"cacheWrite5m":3.75,"cacheWrite1h":6},
  "claude-opus-4":{"input":15,"output":75,"cacheRead":1.5,"cacheWrite5m":18.75,"cacheWrite1h":30},
  "claude-haiku-5-5":{"input":0.1,"output":0.5,"cacheRead":0.01,"cacheWrite5m":0.125,"cacheWrite1h":0.2,
    "above":{"tokens":100000,"input":0.5,"output":2.5,"cacheRead":0.05,"cacheWrite5m":0.625,"cacheWrite1h":1}}},
 "openai":{"gpt-6.2-sol":{"input":2,"output":10,"cacheRead":0.1,"cacheWrite30m":2.5,"cacheWrite12h":5,
    "above":{"tokens":272000,"input":4,"output":15,"cacheRead":0.2,"cacheWrite30m":5,"cacheWrite12h":10}},
  "gpt-5":{"input":1.25,"output":10,"cacheRead":0.125},"gpt-4.1":{"input":2,"output":8,"cacheRead":0.5},
  "gpt-5-pro":{"input":15,"output":120}}}`

func TestCost(t *testing.T) {
	table, err := loadPrices([]byte(fixturePrices))
	if err != nil {
		t.Fatal(err)
	}
	// 5 minute and 1 hour writes priced apart; whole micro-dollars.
	p, _, _ := table.priceOf(kindClaude, "claude-sonnet-4-5")
	c := costMicroUSD(p, usage{Input: 1000, Output: 100, CacheRead: 10000, CacheWrite5m: 1000, CacheWrite1h: 1000})
	if c["input"] != 3000 || c["output"] != 1500 || c["cache-read"] != 3000 || c["cache-write"] != 3750+6000 {
		t.Errorf("cost %v", c)
	}
	// Over the row's threshold the whole request is priced at its higher prices.
	p, _, _ = table.priceOf(kindClaude, "claude-haiku-5-5")
	if c := costMicroUSD(p, usage{Input: 1000, CacheRead: 99000}); c["input"] != 100 {
		t.Errorf("at 100k: %v", c)
	}
	if c := costMicroUSD(p, usage{Input: 1000, CacheRead: 99001}); c["input"] != 500 || c["cache-read"] != 4950 {
		t.Errorf("over 100k: %v", c)
	}
	// OpenAI's writes per TTL: 100k 12 hour writes on gpt-6.2-sol bill $0.50, not $0.20 as input.
	p, _, _ = table.priceOf(kindCodex, "gpt-6.2-sol")
	if c := costMicroUSD(p, usage{CacheWrite12h: 100000}); c["cache-write"] != 500000 || c["input"] != 0 {
		t.Errorf("12h writes: %v", c)
	}
	if c := costMicroUSD(p, usage{CacheWrite30m: 1000}); c["cache-write"] != 2500 {
		t.Errorf("30m writes: %v", c)
	}
	// Writes count toward the long-context threshold, and are priced at its tier then.
	if c := costMicroUSD(p, usage{Input: 1000, CacheWrite30m: 271001}); c["input"] != 4000 || c["cache-write"] != 1355005 {
		t.Errorf("long context: %v", c)
	}
	// A row the page lists no write price for: 1.25 and 2.5 times input.
	p, _, _ = table.priceOf(kindCodex, "gpt-5")
	if c := costMicroUSD(p, usage{CacheWrite30m: 100, CacheWrite12h: 100}); c["cache-write"] != 469 {
		t.Errorf("fallback writes: %v", c)
	}
	// A model without cached input prices a cached token as input.
	p, _, _ = table.priceOf(kindCodex, "gpt-5-pro")
	if c := costMicroUSD(p, usage{CacheRead: 10}); c["cache-read"] != 150 {
		t.Errorf("gpt-5-pro cached: %v", c)
	}

	for _, tc := range []struct{ vendor, model, row string }{
		{kindClaude, "claude-sonnet-4-5-20250929", "claude-sonnet-4-5"},
		{kindCodex, "gpt-5-2025-08-07", "gpt-5"},
		{kindCodex, "gpt-4.1-2025-04-14", "gpt-4.1"},
		{kindClaude, "claude-opus-4-5", ""},
		{kindCodex, "gpt-5.5", ""},
		{kindCodex, "gpt-5-20250807", ""},
		{kindClaude, "claude-sonnet-4-5-2025-09-29", ""},
		{kindClaude, "claude-sonnet-4-5-20250929-20250929", ""},
		{kindClaude, "gpt-5", ""}, // each vendor's table prices its own ids only
	} {
		_, row, unpriced := table.priceOf(tc.vendor, tc.model)
		if row != tc.row || unpriced != (tc.row == "") {
			t.Errorf("%s %s: row %q unpriced %v, want %q", tc.vendor, tc.model, row, unpriced, tc.row)
		}
	}
	// Unpriced: the vendor's highest price per column, the higher tiers included.
	p, _, _ = table.priceOf(kindClaude, "claude-opus-4-5")
	if p.Input != 15 || p.Output != 75 || p.cacheRead() != 1.5 || p.CacheWrite5m != 18.75 || p.CacheWrite1h != 30 {
		t.Errorf("unpriced anthropic: %+v", p)
	}
	p, _, _ = table.priceOf(kindCodex, "gpt-5.5")
	if p.Input != 15 || p.Output != 120 || p.cacheRead() != 15 {
		t.Errorf("unpriced openai: %+v %v", p, p.cacheRead())
	}
	if _, err := loadPrices([]byte(`{"anthropic":{}}`)); err == nil {
		t.Error("a table without rows must be refused")
	}
}
