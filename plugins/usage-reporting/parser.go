package usagereporting

import (
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

// maxParseBytes is how much of one response the usage parser may hold
// before it stops looking. It is a parse budget, not a retained body: the
// bytes are still passed on to whoever reads the response.
const maxParseBytes = 2 << 20

// modelUsageParser follows WellCode's ModelUsageParser. Usage is an
// upstream snapshot, never a delta, so a later usage object replaces the
// previous one as a whole.
type modelUsageParser struct {
	protocol  string
	streaming bool

	text         utf8Stream
	sse          sseDecoder
	pendingBytes int
	jsonText     strings.Builder
	disabled     bool
	finished     bool

	terminal  string
	snapshot  usageSnapshot
	haveUsage bool
}

func newModelUsageParser(protocol string, streaming bool) *modelUsageParser {
	return &modelUsageParser{protocol: protocol, streaming: streaming}
}

func (p *modelUsageParser) push(data []byte) {
	if p.disabled || p.finished {
		return
	}
	p.pendingBytes += len(data)
	if p.pendingBytes > maxParseBytes {
		p.disabled = true
		p.jsonText.Reset()
		p.sse.reset()
		return
	}
	text := p.text.write(data, false)
	if !p.streaming {
		p.jsonText.WriteString(text)
		return
	}
	frames := p.sse.push(text)
	if len(frames) > 0 {
		p.pendingBytes = 0
	}
	for _, frame := range frames {
		p.accept(frame)
	}
}

func (p *modelUsageParser) finish() {
	if p.disabled || p.finished {
		return
	}
	p.finished = true
	if !p.streaming {
		p.accept(p.jsonText.String() + p.text.write(nil, true))
		return
	}
	frames := p.sse.push(p.text.write(nil, true))
	frames = append(frames, p.sse.finish()...)
	for _, frame := range frames {
		p.accept(frame)
	}
}

func (p *modelUsageParser) accept(text string) {
	if text == "[DONE]" {
		if p.terminal == "" {
			p.terminal = "completed"
		}
		return
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return
	}
	event := objectOf(value)
	if event == nil {
		return
	}

	if truthy(event["error"]) || stringOf(event["type"]) == "error" || stringOf(event["type"]) == "response.failed" {
		p.terminal = "failed"
	}
	if stringOf(event["type"]) == "response.incomplete" || stringOf(event["status"]) == "incomplete" {
		p.terminal = "partial"
	}
	if stringOf(event["type"]) == "response.completed" || stringOf(event["status"]) == "completed" {
		if p.terminal == "" {
			p.terminal = "completed"
		}
	}

	response := event
	if p.protocol == protocolResponses {
		if v, ok := event["response"]; ok && truthy(v) {
			response = objectOf(v)
		}
	}
	usage := objectOf(response["usage"])
	if len(usage) == 0 {
		return
	}

	chat := p.protocol == protocolChat
	var input, output any
	var cacheDetails, reasoningDetails any
	if chat {
		input, output = usage["prompt_tokens"], usage["completion_tokens"]
		cacheDetails, reasoningDetails = usage["prompt_tokens_details"], usage["completion_tokens_details"]
	} else {
		input, output = usage["input_tokens"], usage["output_tokens"]
		cacheDetails, reasoningDetails = usage["input_tokens_details"], usage["output_tokens_details"]
	}
	in, out := safeInt(input), safeInt(output)
	var total *int64
	if n := safeInt(usage["total_tokens"]); n != nil {
		total = n
	} else if in != nil && out != nil && *in+*out <= maxSafeInteger {
		sum := *in + *out
		total = &sum
	}
	status := "unknown"
	switch {
	case in != nil && out != nil:
		status = "complete"
	case in != nil || out != nil || total != nil:
		status = "partial"
	}
	cacheRead := safeInt(objectOf(cacheDetails)["cached_tokens"])
	reasoning := safeInt(objectOf(reasoningDetails)["reasoning_tokens"])
	snapshot := usageSnapshot{
		input: in, output: out, total: total,
		cacheRead: cacheRead, reasoning: reasoning,
		status:        status,
		resolvedModel: p.snapshot.resolvedModel,
	}
	if model, ok := response["model"].(string); ok && model != "" && textLen(model) <= 200 {
		snapshot.resolvedModel = model
	}
	p.snapshot = snapshot
	p.haveUsage = true
}

func objectOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// truthy follows the JavaScript truthiness the reference parser uses for
// value.error and value.response.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, err := x.Float64()
		return err == nil && f != 0
	case float64:
		return x != 0
	default:
		return true
	}
}

// utf8Stream decodes bytes the way TextDecoder does with stream: true:
// a multi-byte character split across reads waits for its remaining bytes.
type utf8Stream struct {
	pending []byte
}

func (d *utf8Stream) write(data []byte, final bool) string {
	buf := make([]byte, 0, len(d.pending)+len(data))
	buf = append(buf, d.pending...)
	buf = append(buf, data...)
	if final {
		d.pending = nil
		return strings.ToValidUTF8(string(buf), "\uFFFD")
	}
	cut := len(buf)
	for i := max(0, len(buf)-utf8.UTFMax); i < len(buf); i++ {
		if utf8.RuneStart(buf[i]) && !utf8.FullRune(buf[i:]) {
			cut = i
			break
		}
	}
	d.pending = append(d.pending[:0], buf[cut:]...)
	return strings.ToValidUTF8(string(buf[:cut]), "\uFFFD")
}

// sseDecoder matches the reference SseDecoder: events are separated by a
// blank line, lines beginning with a colon are comments, and a frame's
// data lines are joined with newlines.
type sseDecoder struct {
	buffer string
}

func (d *sseDecoder) reset() { d.buffer = "" }

func (d *sseDecoder) push(text string) []string {
	d.buffer += text
	var out []string
	for {
		index, length, ok := sseBoundary(d.buffer)
		if !ok {
			return out
		}
		raw := d.buffer[:index]
		d.buffer = d.buffer[index+length:]
		if strings.TrimSpace(raw) != "" {
			out = append(out, sseData(raw))
		}
	}
}

func (d *sseDecoder) finish() []string {
	if strings.TrimSpace(d.buffer) == "" {
		d.buffer = ""
		return nil
	}
	raw := d.buffer
	d.buffer = ""
	return []string{sseData(raw)}
}

func sseBoundary(s string) (index, length int, ok bool) {
	lf := strings.Index(s, "\n\n")
	crlf := strings.Index(s, "\r\n\r\n")
	if lf < 0 && crlf < 0 {
		return 0, 0, false
	}
	if crlf >= 0 && (lf < 0 || crlf <= lf) {
		return crlf, 4, true
	}
	return lf, 2, true
}

func sseData(raw string) string {
	var data []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if !found {
			field, value = line, ""
		}
		value = strings.TrimPrefix(value, " ")
		if field == "data" {
			data = append(data, value)
		}
	}
	return strings.Join(data, "\n")
}
