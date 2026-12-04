package core

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"strings"
	"sync"
)

// The meter (plan 10): every 2xx answer of a model call is read while its bytes pass to the client,
// and its model and token counts are recorded once, when the body ends or is closed. Nothing of a
// request or an answer is kept beyond the counts and the model name.

// usage is one answer's counts. Input is ordinary input only: neither the cache reads nor the cache
// writes, which each have a price of their own. Anthropic writes for 5 minutes or 1 hour, OpenAI for
// 30 minutes or 12 hours.
type usage struct {
	Model                                                string
	Input, Output, CacheRead, CacheWrite5m, CacheWrite1h int64
	CacheWrite30m, CacheWrite12h                         int64
	// partial: read without its terminal usage event (a stream cut after message_start), so the
	// counts are its first ones and the answer counts as unmetered too.
	partial bool
}

const (
	meterLineMax = 1 << 20  // an SSE line of Anthropic's above it is skipped; OpenAI's: meterJSONMax
	meterJSONMax = 16 << 20 // a JSON answer above it is not read
	modelNameMax = 200      // holo's VibemonUsageEntry.model: required, max=200
)

// meter wraps an answer's body. done runs once, with ok false when nothing could be read.
type meter struct {
	io.ReadCloser
	kind   string // kindClaude (Anthropic's shapes) or kindCodex (OpenAI's)
	stream bool
	buf    bytes.Buffer // the current SSE line, or the whole JSON body
	skip   bool         // the current SSE line is above meterLineMax
	over   bool         // the JSON body is above meterJSONMax
	once   sync.Once
	done   func(usage, bool)

	// Anthropic's stream: message_start and the last message_delta.
	start, delta *anthropicUsage
	model        string
	// OpenAI's stream: the last event that carries response.usage.
	openai *openaiAnswer
}

// lineMax: OpenAI's one usage-bearing event, response.completed, carries the whole response with its
// encrypted reasoning, so a long codex answer has a line far above 1 MiB; it is read up to the JSON
// bound rather than skipped (which would record nothing).
func (m *meter) lineMax() int {
	if m.kind == kindCodex {
		return meterJSONMax
	}
	return meterLineMax
}

func newMeter(kind, contentType string, body io.ReadCloser, done func(usage, bool)) io.ReadCloser {
	return &meter{ReadCloser: body, kind: kind, stream: strings.HasPrefix(contentType, "text/event-stream"), done: done}
}

func (m *meter) Read(p []byte) (int, error) {
	n, err := m.ReadCloser.Read(p)
	m.feed(p[:n])
	if err != nil {
		m.finish()
	}
	return n, err
}

func (m *meter) Close() error {
	err := m.ReadCloser.Close()
	m.finish()
	return err
}

func (m *meter) feed(b []byte) {
	if !m.stream {
		if m.buf.Len()+len(b) > meterJSONMax {
			m.over = true
			m.buf.Reset()
		}
		if !m.over {
			m.buf.Write(b)
		}
		return
	}
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		chunk := b
		if i >= 0 {
			chunk = b[:i]
		}
		if !m.skip {
			if m.buf.Len()+len(chunk) > m.lineMax() {
				m.skip = true
				m.buf.Reset()
			} else {
				m.buf.Write(chunk)
			}
		}
		if i < 0 {
			return
		}
		if !m.skip {
			m.line(bytes.TrimRight(m.buf.Bytes(), "\r"))
		}
		m.buf.Reset()
		m.skip = false
		b = b[i+1:]
	}
}

type anthropicUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	CacheCreation            *struct {
		Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
		Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

type openaiAnswer struct {
	Model string `json:"model"`
	Usage *struct {
		InputTokens        int64 `json:"input_tokens"`
		OutputTokens       int64 `json:"output_tokens"`
		InputTokensDetails struct {
			CachedTokens            int64 `json:"cached_tokens"`
			CacheWriteTokens        int64 `json:"cache_write_tokens"`
			CacheWriteTokensDetails struct {
				TTL30m int64 `json:"ttl_30m_tokens"`
				TTL12h int64 `json:"ttl_12h_tokens"`
			} `json:"cache_write_tokens_details"`
		} `json:"input_tokens_details"`
	} `json:"usage"`
}

// line reads one SSE data line.
func (m *meter) line(l []byte) {
	data, ok := bytes.CutPrefix(l, []byte("data:"))
	if !ok {
		return
	}
	data = bytes.TrimSpace(data)
	if m.kind == kindCodex {
		var e struct {
			Response *openaiAnswer `json:"response"`
		}
		if json.Unmarshal(data, &e) == nil && e.Response != nil && e.Response.Usage != nil {
			m.openai = e.Response
		}
		return
	}
	var e struct {
		Type    string `json:"type"`
		Message struct {
			Model string          `json:"model"`
			Usage *anthropicUsage `json:"usage"`
		} `json:"message"`
		Usage *anthropicUsage `json:"usage"`
	}
	if json.Unmarshal(data, &e) != nil {
		return
	}
	switch e.Type {
	case "message_start":
		m.model, m.start = e.Message.Model, e.Message.Usage
	case "message_delta":
		if e.Usage != nil {
			m.delta = e.Usage
		}
	}
}

func val(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// either is the delta's field when it has it, else the start's.
func either(delta, start *int64) int64 {
	if delta != nil {
		return *delta
	}
	return val(start)
}

func (m *meter) finish() {
	m.once.Do(func() {
		u, ok := m.result()
		if ok && (u.Model == "" || len(u.Model) > modelNameMax) {
			ok = false
		}
		m.done(u, ok)
	})
}

func (m *meter) result() (usage, bool) {
	if !m.stream {
		if m.over {
			return usage{}, false
		}
		return parseUsageJSON(m.kind, m.buf.Bytes())
	}
	if m.kind == kindCodex {
		if m.openai == nil {
			return usage{}, false
		}
		return openaiUsage(m.openai), true
	}
	if m.start == nil {
		return usage{}, false
	}
	d, partial := m.delta, m.delta == nil
	if partial {
		d = &anthropicUsage{} // cut after message_start: its counts, an output of 0
		zero := int64(0)
		d.OutputTokens = &zero
	}
	u := usage{Model: m.model, partial: partial, Input: either(d.InputTokens, m.start.InputTokens), Output: either(d.OutputTokens, m.start.OutputTokens),
		CacheRead: either(d.CacheReadInputTokens, m.start.CacheReadInputTokens)}
	write := either(d.CacheCreationInputTokens, m.start.CacheCreationInputTokens)
	// The 5 minute and 1 hour split is in message_start only: the 1 hour part of it (at most the
	// total) is priced as such, the rest as 5 minute writes.
	if m.start.CacheCreation != nil {
		u.CacheWrite1h = min(m.start.CacheCreation.Ephemeral1h, write)
	}
	u.CacheWrite5m = write - u.CacheWrite1h
	return u, true
}

// openaiUsage: input_tokens holds the cache reads and writes too (OpenAI's prompt-caching guide:
// ordinary input is input_tokens - cached_tokens - cache_write_tokens). A write the TTL split does not
// account for is priced as a 12 hour one, the dearer: an upper bound.
func openaiUsage(a *openaiAnswer) usage {
	d := a.Usage.InputTokensDetails
	u := usage{Model: a.Model, Output: a.Usage.OutputTokens, CacheRead: d.CachedTokens,
		CacheWrite30m: d.CacheWriteTokensDetails.TTL30m, CacheWrite12h: d.CacheWriteTokensDetails.TTL12h}
	if rest := d.CacheWriteTokens - u.CacheWrite30m - u.CacheWrite12h; rest > 0 {
		u.CacheWrite12h += rest
	}
	u.Input = max(0, a.Usage.InputTokens-d.CachedTokens-u.CacheWrite30m-u.CacheWrite12h)
	return u
}

func parseUsageJSON(kind string, body []byte) (usage, bool) {
	if kind == kindCodex {
		var a openaiAnswer
		if json.Unmarshal(body, &a) != nil || a.Usage == nil {
			return usage{}, false
		}
		return openaiUsage(&a), true
	}
	var a struct {
		Model string          `json:"model"`
		Usage *anthropicUsage `json:"usage"`
	}
	if json.Unmarshal(body, &a) != nil || a.Usage == nil {
		return usage{}, false
	}
	u := usage{Model: a.Model, Input: val(a.Usage.InputTokens), Output: val(a.Usage.OutputTokens), CacheRead: val(a.Usage.CacheReadInputTokens)}
	if c := a.Usage.CacheCreation; c != nil {
		u.CacheWrite5m, u.CacheWrite1h = c.Ephemeral5m, c.Ephemeral1h
	} else {
		u.CacheWrite5m = val(a.Usage.CacheCreationInputTokens)
	}
	return u, true
}

// --- prices ----------------------------------------------------------------------

//go:embed prices.json
var embeddedPrices []byte

// price is US dollars per million tokens, which is micro-dollars per token. above, when set, is the
// row's price for a request whose prompt is over above.Tokens (Haiku 5.5 over 100k, OpenAI's long
// context over 272k).
type price struct {
	Input        float64  `json:"input"`
	Output       float64  `json:"output"`
	CacheRead    *float64 `json:"cacheRead"` // absent: a model without cached input, priced as input
	CacheWrite5m float64  `json:"cacheWrite5m"`
	CacheWrite1h float64  `json:"cacheWrite1h"`
	// OpenAI's writes; absent on a row the page lists none for: 1.25 and 2.5 times input, the
	// multipliers of its prompt-caching guide.
	CacheWrite30m *float64 `json:"cacheWrite30m"`
	CacheWrite12h *float64 `json:"cacheWrite12h"`
	Above         *struct {
		Tokens int64 `json:"tokens"`
		price
	} `json:"above"`
}

type priceTable struct {
	AsOf      string           `json:"asOf"`
	Anthropic map[string]price `json:"anthropic"`
	OpenAI    map[string]price `json:"openai"`
	highest   map[string]price // per vendor, per column: what an unpriced model is counted at
}

func loadPrices(raw []byte) (*priceTable, error) {
	var t priceTable
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, err
	}
	if len(t.Anthropic) == 0 || len(t.OpenAI) == 0 {
		return nil, fmt.Errorf("a price table needs anthropic and openai rows")
	}
	t.highest = map[string]price{kindClaude: highestOf(t.Anthropic), kindCodex: highestOf(t.OpenAI)}
	return &t, nil
}

// loadPriceFile is the embedded table, or pricesFile when the configuration names one.
func loadPriceFile(path string) (*priceTable, error) {
	raw := embeddedPrices
	if path != "" {
		var err error
		if raw, err = os.ReadFile(path); err != nil {
			return nil, err
		}
	}
	t, err := loadPrices(raw)
	if err != nil {
		return nil, fmt.Errorf("price table %s: %w", path, err)
	}
	return t, nil
}

func highestOf(rows map[string]price) price {
	var h price
	cr, w30, w12 := 0.0, 0.0, 0.0
	for _, r := range rows {
		for _, p := range []price{r, above(r)} {
			h.Input, h.Output = math.Max(h.Input, p.Input), math.Max(h.Output, p.Output)
			h.CacheWrite5m, h.CacheWrite1h = math.Max(h.CacheWrite5m, p.CacheWrite5m), math.Max(h.CacheWrite1h, p.CacheWrite1h)
			cr, w30, w12 = math.Max(cr, p.cacheRead()), math.Max(w30, p.write30m()), math.Max(w12, p.write12h())
		}
	}
	h.CacheRead, h.CacheWrite30m, h.CacheWrite12h = &cr, &w30, &w12
	return h
}

func (p price) write30m() float64 {
	if p.CacheWrite30m == nil {
		return 1.25 * p.Input
	}
	return *p.CacheWrite30m
}

func (p price) write12h() float64 {
	if p.CacheWrite12h == nil {
		return 2.5 * p.Input
	}
	return *p.CacheWrite12h
}

func above(r price) price {
	if r.Above == nil {
		return r
	}
	return r.Above.price
}

func (p price) cacheRead() float64 {
	if p.CacheRead == nil {
		return p.Input
	}
	return *p.CacheRead
}

var dateSuffix = map[string]*regexp.Regexp{
	kindClaude: regexp.MustCompile(`-[0-9]{8}$`),
	kindCodex:  regexp.MustCompile(`-[0-9]{4}-[0-9]{2}-[0-9]{2}$`),
}

// priceOf is the row of model in its vendor's table: the exact id, else the id with one trailing date
// suffix of that vendor's form stripped (fact 26), else none: unpriced, counted at the vendor's
// highest prices. No match by prefix. row is the table's id, "" for an unpriced model.
func (t *priceTable) priceOf(vendor, model string) (p price, row string, unpriced bool) {
	rows := t.Anthropic
	if vendor == kindCodex {
		rows = t.OpenAI
	}
	if p, ok := rows[model]; ok {
		return p, model, false
	}
	if base := dateSuffix[vendor].ReplaceAllString(model, ""); base != model {
		if p, ok := rows[base]; ok {
			return p, base, false
		}
	}
	return t.highest[vendor], "", true
}

// costMicroUSD is the cost of u per kind of plan 6.3, at p, in whole micro-dollars. The prompt is
// everything read: over p.Above.Tokens the row's higher prices apply to the whole request.
func costMicroUSD(p price, u usage) map[string]int64 {
	if p.Above != nil && u.Input+u.CacheRead+u.cacheWrite() > p.Above.Tokens {
		p = p.Above.price
	}
	round := func(f float64) int64 { return int64(math.Round(f)) }
	return map[string]int64{
		"input":      round(float64(u.Input) * p.Input),
		"output":     round(float64(u.Output) * p.Output),
		"cache-read": round(float64(u.CacheRead) * p.cacheRead()),
		"cache-write": round(float64(u.CacheWrite5m)*p.CacheWrite5m + float64(u.CacheWrite1h)*p.CacheWrite1h +
			float64(u.CacheWrite30m)*p.write30m() + float64(u.CacheWrite12h)*p.write12h()),
	}
}

func (u usage) cacheWrite() int64 {
	return u.CacheWrite5m + u.CacheWrite1h + u.CacheWrite30m + u.CacheWrite12h
}

func (u usage) tokens() map[string]int64 {
	return map[string]int64{"input": u.Input, "output": u.Output, "cache-read": u.CacheRead, "cache-write": u.cacheWrite()}
}
