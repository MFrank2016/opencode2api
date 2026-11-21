package protocol

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"opencode2api/internal/jsonutil"
)

// errStreamUpstreamFailure marks a stream that failed in a way already
// reported, or, in CollapseStream, already recorded, so the caller must not
// report it a second time.
var errStreamUpstreamFailure = errors.New("upstream stream failure delivered")

// errStreamNormalTermination reports that the stream reached its own terminal
// event, so the caller treats it as a success.
var errStreamNormalTermination = errors.New("upstream stream terminated normally")

// errSSEUnexpectedEOF reports a stream that ended without a terminal event.
var errSSEUnexpectedEOF = errors.New("unexpected end of SSE stream")

const maxSSEFrameBytes = 16 << 20

var errSSEFrameTooLarge = errors.New("upstream SSE event exceeds 16 MiB")

// streamTermination records how a transcoded stream ended, so the code after
// readSSE can tell a normal terminal event from an upstream error.
type streamTermination uint8

const (
	streamOpen streamTermination = iota
	streamNormalTermination
	streamErrorTermination
)

// bridgeStreamEvent is one protocol-neutral streaming event, parsed from an
// upstream stream and encoded for the downstream protocol. Kind selects which
// fields matter: "start" (ResponseID, Model), "text", "reasoning" (Text and/or
// Encrypted), "reasoning_signature" (Signature), "tool_start" and "tool_delta"
// (ToolKey, ToolID, ToolName, Text), "usage", "finish" (Stop), "error"
// (Error, ErrorType) and "done".
type bridgeStreamEvent struct {
	Kind       string
	ResponseID string
	Model      string
	Text       string
	Signature  string
	ToolKey    string
	ToolID     string
	ToolName   string
	Stop       string
	Error      string
	ErrorType  string
	Encrypted  string
	Usage      *Usage
}

// TranscodeStream parses an upstream stream of one protocol and re-encodes it
// for another, writing each downstream event as it arrives. It returns the
// usage the emitter collected and whether the upstream reported any.
//
// A nil error means the stream reached its terminal event. Otherwise the error
// is errStreamUpstreamFailure when the failure was already reported in-band,
// the error that ended the read, or ctx.Err() when the client was canceled
// after the stream itself ended cleanly. A stream that ends without a terminal
// event is reported in-band with an error event first, using
// errSSEUnexpectedEOF when nothing more specific is known.
//
// A canceled client gets no synthetic upstream error event: the gateway
// cancels the request context when the client goes away, and writing after
// that only wastes the remaining attempt.
func TranscodeStream(ctx context.Context, w http.ResponseWriter, reader io.Reader, from, to Protocol, model string) (Usage, bool, error) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return Usage{}, false, fmt.Errorf("response writer does not support streaming")
	}
	parser := &bridgeStreamParser{
		protocol:          from,
		tools:             map[string]bool{},
		toolIDs:           map[string]string{},
		toolNames:         map[string]string{},
		responseArgs:      map[string]bool{},
		responseReasoning: map[string]bool{},
	}
	emitter := bridgeStreamEmitter(w, flusher, to, model)
	termination := streamOpen
	readErr := readSSE(reader, func(eventName, data string) error {
		events, err := parser.Parse(eventName, data)
		if err != nil {
			termination = streamErrorTermination
			if emitErr := emitter.Emit(bridgeStreamEvent{Kind: "error", Error: "upstream SSE event could not be decoded", ErrorType: "upstream_error"}); emitErr != nil {
				return emitErr
			}
			return errStreamUpstreamFailure
		}
		for _, event := range events {
			switch event.Kind {
			case "done":
				termination = streamNormalTermination
			case "error":
				termination = streamErrorTermination
				event.Error = "upstream stream failed"
				event.ErrorType = "upstream_error"
			}
			if err := emitter.Emit(event); err != nil {
				return err
			}
			if event.Kind == "done" {
				return errStreamNormalTermination
			}
		}
		return nil
	})
	if readErr != nil {
		if errors.Is(readErr, errStreamNormalTermination) {
			return emitter.usage, emitter.usageReported, nil
		}
		if ClientCanceled(ctx, readErr) {
			return emitter.usage, emitter.usageReported, readErr
		}
		if termination == streamOpen {
			if emitErr := emitUnexpectedStreamError(emitter, readErr); emitErr != nil {
				return emitter.usage, emitter.usageReported, emitErr
			}
		}
		return emitter.usage, emitter.usageReported, readErr
	}
	if termination == streamNormalTermination {
		return emitter.usage, emitter.usageReported, nil
	}
	if termination == streamErrorTermination {
		return emitter.usage, emitter.usageReported, errStreamUpstreamFailure
	}
	if ClientCanceled(ctx, nil) {
		return emitter.usage, emitter.usageReported, ctx.Err()
	}
	if err := emitUnexpectedStreamError(emitter, errSSEUnexpectedEOF); err != nil {
		return emitter.usage, emitter.usageReported, err
	}
	return emitter.usage, emitter.usageReported, errSSEUnexpectedEOF
}

// emitUnexpectedStreamError reports a stream that ended without a terminal
// event, as an in-band error event in the downstream protocol. It returns nil
// once that event is written, and the write error otherwise.
func emitUnexpectedStreamError(emitter *bridgeStreamEncoder, cause error) error {
	message := "upstream SSE stream ended before a terminal event"
	if cause != nil && !errors.Is(cause, errSSEUnexpectedEOF) {
		message = "upstream SSE stream failed"
	}
	err := emitter.Emit(bridgeStreamEvent{Kind: "error", Error: message, ErrorType: "upstream_error"})
	if errors.Is(err, errStreamUpstreamFailure) {
		return nil
	}
	return err
}

// ClientCanceled reports whether a stream error is the client going away,
// either through the stream error itself or through the request context.
func ClientCanceled(ctx context.Context, streamErr error) bool {
	if errors.Is(streamErr, context.Canceled) {
		return true
	}
	return ctx != nil && ctx.Err() != nil
}

// ForwardStream relays complete, valid same-protocol SSE frames unchanged and
// flushes each one while tracking usage. Error frames are replaced with a
// generic failure because upstream errors may echo credentials. A malformed,
// oversized or unterminated frame is never written downstream. Before the
// first frame a failure is a JSON 502; later failures are SSE error events.
// A canceled client gets no synthetic error event.
func ForwardStream(ctx context.Context, w http.ResponseWriter, reader io.Reader, protocol Protocol, model string) (Usage, bool, error) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return Usage{}, false, fmt.Errorf("response writer does not support streaming")
	}
	observer := streamUsageObserver(protocol)
	committed := false
	observer.forward = func(frame []byte) error {
		committed = true
		written, err := w.Write(frame)
		if err == nil && written != len(frame) {
			err = io.ErrShortWrite
		}
		if err != nil {
			return &ClientWriteError{Err: err}
		}
		flusher.Flush()
		return nil
	}
	_, copyErr := io.Copy(observer, reader)
	usage := observer.Finish()
	if errors.Is(copyErr, errStreamNormalTermination) {
		return usage, observer.Reported(), nil
	}
	if ClientCanceled(ctx, copyErr) {
		if copyErr == nil {
			copyErr = ctx.Err()
		}
		return usage, observer.Reported(), copyErr
	}
	var writeErr *ClientWriteError
	if errors.As(copyErr, &writeErr) {
		return usage, observer.Reported(), copyErr
	}
	cause := observer.ParseError()
	if copyErr != nil {
		cause = copyErr
	}
	if cause == nil {
		cause = errSSEUnexpectedEOF
	}
	if !committed {
		w.Header().Del("X-Accel-Buffering")
		WriteError(w, protocol, http.StatusBadGateway, "upstream SSE stream failed", "upstream_error", "")
		return usage, observer.Reported(), cause
	}
	emitter := bridgeStreamEmitter(w, flusher, protocol, model)
	if err := emitUnexpectedStreamError(emitter, cause); err != nil {
		return usage, observer.Reported(), err
	}
	return usage, observer.Reported(), cause
}

// RenameStreamReader wraps an SSE stream reader and rewrites aliased tool call
// names back to the names the client declared before downstream parsers or
// writers consume the stream. An empty rename set returns reader unchanged.
//
// It is a pull-based transform instead of a goroutine plus io.Pipe so a client
// that disconnects mid-stream cannot strand a blocked writer. Chat frames go
// through the fragment-aware rewriter, while the other protocols use the
// stateless RenameResponseTool rewrite on each frame.
func RenameStreamReader(reader io.Reader, protocol Protocol, renames *ToolRenames) io.Reader {
	if !renames.Active() {
		return reader
	}
	return &renameStreamReader{
		buffer:  bufio.NewReaderSize(reader, 64<<10),
		renamer: &streamToolRenamer{protocol: protocol, renames: renames, tools: map[string]*streamToolRenameState{}, droppedBlocks: map[string]bool{}},
	}
}

// renameStreamReader is the io.Reader RenameStreamReader returns: it reads the
// upstream stream line by line, rewrites the data lines that need it, and
// serves the rewritten bytes, carrying an error over to the next Read.
type renameStreamReader struct {
	buffer  *bufio.Reader
	renamer *streamToolRenamer
	pending []byte
	err     error
	// eventLine holds an SSE "event:" line until its data line decides whether
	// the event survives, so a dropped data line cannot leave an empty event.
	eventLine []byte
}

// Read returns the rewritten stream bytes, buffering one line at a time.
func (reader *renameStreamReader) Read(data []byte) (int, error) {
	for len(reader.pending) == 0 {
		if reader.err != nil {
			return 0, reader.err
		}
		var lineBytes []byte
		var err error
		for {
			var part []byte
			part, err = reader.buffer.ReadSlice('\n')
			if len(lineBytes)+len(part) > maxSSEFrameBytes {
				reader.err = errSSEFrameTooLarge
				return 0, reader.err
			}
			lineBytes = append(lineBytes, part...)
			if !errors.Is(err, bufio.ErrBufferFull) {
				break
			}
		}
		line := string(lineBytes)
		if len(line) > 0 {
			reader.pending = reader.rewriteLine(line)
		}
		if err != nil {
			// The final chunk is drained before the error is reported so a
			// truncated stream still delivers every byte the upstream sent.
			reader.err = err
			if errors.Is(err, io.EOF) {
				if final := reader.renamer.finish(); len(final) > 0 {
					if len(reader.pending) > 0 && !bytes.HasSuffix(reader.pending, []byte("\n\n")) && !bytes.HasSuffix(reader.pending, []byte("\r\n\r\n")) {
						if !bytes.HasSuffix(reader.pending, []byte("\n")) {
							reader.pending = append(reader.pending, '\n')
						}
						reader.pending = append(reader.pending, '\n')
					}
					reader.pending = append(reader.pending, final...)
				}
			}
			if len(reader.pending) == 0 {
				return 0, err
			}
		}
	}
	n := copy(data, reader.pending)
	reader.pending = reader.pending[n:]
	return n, nil
}

// rewriteLine transforms one complete SSE line, preserving its original bytes
// and terminator whenever nothing needs to be rewritten.
func (reader *renameStreamReader) rewriteLine(line string) []byte {
	body, terminator := line, ""
	if trimmed := strings.TrimSuffix(line, "\n"); trimmed != line {
		terminator = "\n"
		body = trimmed
		if trimmed = strings.TrimSuffix(body, "\r"); trimmed != body {
			terminator = "\r\n"
			body = trimmed
		}
	}
	if !strings.HasPrefix(body, "data:") {
		if strings.HasPrefix(body, "event:") {
			reader.eventLine = append(reader.eventLine[:0], line...)
			return nil
		}
		if len(reader.eventLine) > 0 {
			out := append(append([]byte{}, reader.eventLine...), []byte(line)...)
			reader.eventLine = nil
			return out
		}
		return []byte(line)
	}
	raw := strings.TrimSpace(strings.TrimPrefix(body, "data:"))
	if raw == "" {
		if len(reader.eventLine) > 0 {
			out := append(append([]byte{}, reader.eventLine...), []byte(line)...)
			reader.eventLine = nil
			return out
		}
		return []byte(line)
	}
	if raw == "[DONE]" {
		prefix := reader.renamer.drainBefore()
		if len(reader.eventLine) > 0 {
			prefix = append(prefix, reader.eventLine...)
			reader.eventLine = nil
		}
		if final := reader.renamer.finish(); len(final) > 0 {
			prefix = append(prefix, final...)
		}
		if len(prefix) > 0 {
			return append(prefix, []byte(line)...)
		}
		return []byte(line)
	}
	rewritten := reader.renamer.rewriteFrame(raw)
	if rewritten == nil {
		// The whole event was an upstream tool call the caller cannot execute.
		// Its event: line is dropped with it.
		reader.eventLine = nil
		return reader.renamer.drainBefore()
	}
	var out []byte
	if string(rewritten) == raw {
		out = []byte(line)
	} else {
		out = []byte("data: " + string(rewritten) + terminator)
	}
	// A queued event (a rewritten document flushed before this line) must come
	// first; the current event's own label follows it, then the data line.
	prefix := reader.renamer.drainBefore()
	if len(reader.eventLine) > 0 {
		prefix = append(prefix, reader.eventLine...)
		reader.eventLine = nil
	}
	if len(prefix) > 0 {
		return append(prefix, out...)
	}
	return out
}

// streamToolRenameState tracks how one tool call's name was resolved while a
// stream is rewritten. Chat deltas may repeat a growing name prefix or append
// fragments, so a value that is still a prefix of a known wire name is held
// back until it either completes the match or diverges.
type streamToolRenameState struct {
	decided          bool
	renamed          bool
	dropped          bool
	pending          string
	pendingArguments strings.Builder
	// argPairs are the argument-key renames for this call, and argBuffer holds
	// its whole argument document while the call is streamed. Buffering lets a
	// key split across chunks be rewritten as one JSON object at the end.
	argPairs    []ArgRename
	argBuffer   strings.Builder
	callIndex   any
	choiceIndex any
}

// streamToolRenamer rewrites the tool names of one protocol's SSE frames,
// keeping per-tool state across frames so a name split over several Chat
// chunks is reassembled before it is matched.
type streamToolRenamer struct {
	protocol Protocol
	renames  *ToolRenames
	tools    map[string]*streamToolRenameState
	order    []string
	// droppedBlocks tracks Anthropic block indexes and Responses item keys whose
	// tool-call start was withheld, so the matching deltas and stop events are
	// dropped too instead of describing a block the client never saw.
	droppedBlocks map[string]bool
	// argBlocks tracks Anthropic blocks and Responses items whose argument
	// document is buffered for rewriting, keyed the same way as droppedBlocks.
	argBlocks map[string]*streamArgState
	// choices records, per Chat choice, whether any call survived or was
	// withheld, so a finish frame can demote a tool_calls stop with no call.
	choices map[string]*streamChoiceState
	// before holds complete SSE events to emit ahead of the current line, used
	// when a buffered argument document is flushed just before its block ends.
	before [][]byte
}

// streamArgState buffers one non-Chat tool call's streamed argument document so
// it can be rewritten as a whole when the block closes.
type streamArgState struct {
	pairs  []ArgRename
	buffer strings.Builder
}

// streamChoiceState records whether a Chat choice kept or withheld any tool
// call across every frame of the stream.
type streamChoiceState struct {
	kept    bool
	dropped bool
}

// choiceState returns the per-choice call bookkeeping, creating it on first
// sight.
func (renamer *streamToolRenamer) choiceState(index any) *streamChoiceState {
	if renamer.choices == nil {
		renamer.choices = map[string]*streamChoiceState{}
	}
	key := fmt.Sprint(index)
	state := renamer.choices[key]
	if state == nil {
		state = &streamChoiceState{}
		renamer.choices[key] = state
	}
	return state
}

// argBlock returns the buffered-argument state for a block or item key.
func (renamer *streamToolRenamer) argBlock(key string) *streamArgState {
	if renamer.argBlocks == nil {
		renamer.argBlocks = map[string]*streamArgState{}
	}
	state := renamer.argBlocks[key]
	if state == nil {
		state = &streamArgState{}
		renamer.argBlocks[key] = state
	}
	return state
}

// drainBefore returns the queued events and clears the queue.
func (renamer *streamToolRenamer) drainBefore() []byte {
	if len(renamer.before) == 0 {
		return nil
	}
	var out []byte
	for _, event := range renamer.before {
		out = append(out, event...)
	}
	renamer.before = nil
	return out
}

// rewriteFrame rewrites one SSE data payload, which is raw JSON text. Frames
// that cannot carry a tool name are returned untouched, so only a payload that
// mentions a client alias (Anthropic and Responses) or "tool_calls" (Chat) is
// decoded.
func (renamer *streamToolRenamer) rewriteFrame(raw string) []byte {
	if renamer.protocol != Chat {
		return renamer.rewriteNonChatFrame(raw)
	}
	if !strings.Contains(raw, `"tool_calls"`) && !strings.Contains(raw, `"finish_reason"`) {
		return []byte(raw)
	}
	return renamer.rewriteChatFrame(raw)
}

// rewriteNonChatFrame rewrites one Anthropic or Responses SSE event. When the
// event starts a tool call the caller cannot execute, it returns nil so the
// event and the deltas that follow it are withheld.
func (renamer *streamToolRenamer) rewriteNonChatFrame(raw string) []byte {
	body := []byte(raw)
	if renamer.renames.HasFilter() {
		if drop, handled := renamer.filterNonChatFrame(raw); handled && drop {
			return nil
		}
	}
	if renamer.protocol == Anthropic {
		if out, handled := renamer.rewriteAnthropicArgs(raw); handled {
			return out
		}
	} else if renamer.protocol == Responses {
		if out, handled := renamer.rewriteResponsesArgs(raw); handled {
			return out
		}
	}
	if !mayCarryToolName(body) {
		return body
	}
	return RenameResponseTool(body, renamer.protocol, renamer.renames)
}

// rewriteAnthropicArgs buffers an Anthropic tool block's input_json_delta
// fragments and re-emits the rewritten document before content_block_stop. It
// reports handled when it decided the event's output outright; a start event is
// not handled so the name rewrite still runs.
func (renamer *streamToolRenamer) rewriteAnthropicArgs(raw string) ([]byte, bool) {
	if !strings.Contains(raw, "content_block") {
		return nil, false
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, false
	}
	key := "idx:" + fmt.Sprint(payload["index"])
	switch jsonutil.StringAt(payload, "type") {
	case "content_block_start":
		block, _ := payload["content_block"].(map[string]any)
		if block == nil || jsonutil.StringAt(block, "type") != "tool_use" {
			return nil, false
		}
		if pairs := renamer.renames.argRenamesFor(jsonutil.StringAt(block, "name")); len(pairs) > 0 {
			renamer.argBlock(key).pairs = pairs
		}
		return nil, false
	case "content_block_delta":
		state := renamer.argBlocks[key]
		if state == nil || len(state.pairs) == 0 {
			return nil, false
		}
		delta, _ := payload["delta"].(map[string]any)
		if jsonutil.StringAt(delta, "type") != "input_json_delta" {
			return nil, false
		}
		if fragment, ok := delta["partial_json"].(string); ok {
			state.buffer.WriteString(fragment)
			return nil, true
		}
		return nil, false
	case "content_block_stop":
		state := renamer.argBlocks[key]
		if state == nil || len(state.pairs) == 0 {
			return nil, false
		}
		delete(renamer.argBlocks, key)
		if state.buffer.Len() == 0 {
			return nil, false
		}
		event := map[string]any{
			"type":  "content_block_delta",
			"index": payload["index"],
			"delta": map[string]any{
				"type":         "input_json_delta",
				"partial_json": RemapArgsJSON(state.buffer.String(), state.pairs),
			},
		}
		encoded, err := json.Marshal(event)
		if err != nil {
			return nil, false
		}
		block := append([]byte("event: content_block_delta\ndata: "), encoded...)
		renamer.before = append(renamer.before, append(block, '\n', '\n'))
		return nil, false
	}
	return nil, false
}

// rewriteResponsesArgs buffers a Responses function call's argument deltas and
// re-emits the rewritten document just before the done event, which is itself
// rewritten. It reports handled when it produced the event's output.
func (renamer *streamToolRenamer) rewriteResponsesArgs(raw string) ([]byte, bool) {
	if !strings.Contains(raw, "output_item") && !strings.Contains(raw, "function_call_arguments") {
		return nil, false
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, false
	}
	switch jsonutil.StringAt(payload, "type") {
	case "response.output_item.added":
		item, _ := payload["item"].(map[string]any)
		if item == nil {
			return nil, false
		}
		switch jsonutil.StringAt(item, "type") {
		case "function_call", "custom_tool_call":
			if pairs := renamer.renames.argRenamesFor(jsonutil.StringAt(item, "name")); len(pairs) > 0 {
				renamer.argBlock(responseItemKey(payload, item)).pairs = pairs
			}
		}
		return nil, false
	case "response.function_call_arguments.delta":
		key := responseItemKey(payload, nil)
		state := renamer.argBlocks[key]
		if state == nil || len(state.pairs) == 0 {
			return nil, false
		}
		if fragment, ok := payload["delta"].(string); ok {
			state.buffer.WriteString(fragment)
			return nil, true
		}
		return nil, false
	case "response.function_call_arguments.done":
		key := responseItemKey(payload, nil)
		state := renamer.argBlocks[key]
		if state == nil || len(state.pairs) == 0 {
			return nil, false
		}
		arguments, _ := payload["arguments"].(string)
		if state.buffer.Len() > 0 {
			event := map[string]any{
				"type":         "response.function_call_arguments.delta",
				"item_id":      payload["item_id"],
				"output_index": payload["output_index"],
				"delta":        RemapArgsJSON(state.buffer.String(), state.pairs),
			}
			encoded, err := json.Marshal(event)
			if err == nil {
				renamer.before = append(renamer.before, append(append([]byte("event: response.function_call_arguments.delta\ndata: "), encoded...), '\n', '\n'))
			}
			state.buffer.Reset()
		}
		payload["arguments"] = RemapArgsJSON(arguments, state.pairs)
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, false
		}
		return encoded, true
	case "response.output_item.done":
		item, _ := payload["item"].(map[string]any)
		key := responseItemKey(payload, item)
		state := renamer.argBlocks[key]
		if state == nil || len(state.pairs) == 0 {
			return nil, false
		}
		delete(renamer.argBlocks, key)
		if item != nil {
			if arguments, ok := item["arguments"].(string); ok {
				item["arguments"] = RemapArgsJSON(arguments, state.pairs)
			}
			if input, ok := item["input"].(string); ok {
				item["input"] = RemapArgsJSON(input, state.pairs)
			}
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, false
		}
		return encoded, true
	}
	return nil, false
}

// filterNonChatFrame decides whether one Anthropic/Responses event belongs to a
// tool call that must be withheld. handled reports whether the event was a
// tool-call lifecycle event the filter understands; drop reports the decision.
func (renamer *streamToolRenamer) filterNonChatFrame(raw string) (drop, handled bool) {
	switch renamer.protocol {
	case Anthropic:
		if !strings.Contains(raw, "content_block") {
			return false, false
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			return false, false
		}
		index := fmt.Sprint(payload["index"])
		switch jsonutil.StringAt(payload, "type") {
		case "content_block_start":
			block, _ := payload["content_block"].(map[string]any)
			if block == nil {
				return false, true
			}
			switch jsonutil.StringAt(block, "type") {
			case "tool_use", "server_tool_use":
				if renamer.renames.ShouldDrop(jsonutil.StringAt(block, "name")) {
					renamer.droppedBlocks[index] = true
					return true, true
				}
			}
			return false, true
		case "content_block_delta", "content_block_stop":
			return renamer.droppedBlocks[index], true
		}
		return false, false
	case Responses:
		if !strings.Contains(raw, "output_item") && !strings.Contains(raw, "function_call_arguments") {
			return false, false
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			return false, false
		}
		switch jsonutil.StringAt(payload, "type") {
		case "response.output_item.added":
			item, _ := payload["item"].(map[string]any)
			if item == nil {
				return false, true
			}
			switch jsonutil.StringAt(item, "type") {
			case "function_call", "custom_tool_call":
				if renamer.renames.ShouldDrop(jsonutil.StringAt(item, "name")) {
					if key := responseItemKey(payload, item); key != "" {
						renamer.droppedBlocks[key] = true
					}
					return true, true
				}
			}
			return false, true
		case "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.output_item.done":
			key := responseItemKey(payload, nil)
			return key != "" && renamer.droppedBlocks[key], true
		}
		return false, false
	}
	return false, false
}

// responseItemKey returns the stable key one Responses tool-call event uses to
// refer to its item: the item id when present, else the output index.
func responseItemKey(payload, item map[string]any) string {
	if item != nil {
		if id := jsonutil.StringAt(item, "id"); id != "" {
			return "id:" + id
		}
		if index, ok := item["output_index"]; ok {
			return "idx:" + fmt.Sprint(index)
		}
	}
	if id := jsonutil.StringAt(payload, "item_id"); id != "" {
		return "id:" + id
	}
	if index, ok := payload["output_index"]; ok {
		return "idx:" + fmt.Sprint(index)
	}
	return ""
}

// chatCallKey returns the identity one streamed Chat call uses across frames.
// The choice prefix keeps completions that restart their tool indices apart;
// the call index, then id, then array position identifies the call itself.
func chatCallKey(choiceIndex any, call map[string]any, callIndex int) string {
	return fmt.Sprint(choiceIndex) + "\x00" + fmt.Sprint(jsonutil.FirstAny(call["index"], jsonutil.StringAt(call, "id"), callIndex))
}

// rewriteChatFrame rewrites the tool names of one Chat chunk. Tool calls are
// keyed by index, then id, then array position, and each name fragment is fed
// through applyNameFragment so a name split across chunks is restored as a
// whole. It returns the frame unchanged when nothing was rewritten.
func (renamer *streamToolRenamer) rewriteChatFrame(raw string) []byte {
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return []byte(raw)
	}
	changed := false
	for choicePosition, rawChoice := range jsonutil.SliceAt(payload, "choices") {
		choice, _ := rawChoice.(map[string]any)
		choiceIndex := choice["index"]
		if choiceIndex == nil {
			choiceIndex = choicePosition
		}
		finishReason, hasFinishReason := choice["finish_reason"].(string)
		finished := hasFinishReason && finishReason != ""
		seen := map[string]bool{}
		for _, container := range []string{"delta", "message"} {
			message, _ := choice[container].(map[string]any)
			if message == nil {
				continue
			}
			for callIndex, rawCall := range jsonutil.SliceAt(message, "tool_calls") {
				call, _ := rawCall.(map[string]any)
				function, _ := call["function"].(map[string]any)
				if function == nil {
					continue
				}
				// Tool indices restart at zero in each choice. Keeping the choice
				// in the key prevents one completion from consuming another's name.
				key := chatCallKey(choiceIndex, call, callIndex)
				state := renamer.toolState(key)
				state.callIndex = jsonutil.FirstAny(call["index"], callIndex)
				state.choiceIndex = choiceIndex
				seen[key] = true
				if name, ok := function["name"].(string); ok && name != "" {
					if renamer.applyNameFragment(state, function, name) {
						changed = true
					}
				}
				if arguments, exists := function["arguments"]; exists && !state.decided {
					if renamer.renames.HasLongerPrefix(state.pending) || renamer.renames.ManifestHasPrefix(state.pending) {
						if fragment, ok := arguments.(string); ok {
							state.pendingArguments.WriteString(fragment)
							delete(function, "arguments")
							changed = true
						}
					} else {
						if state.pending != "" {
							function["name"] = state.pending
							changed = true
						}
						state.decided = true
					}
				}
				if state.decided && renamer.releasePendingArguments(state, function) {
					changed = true
				}
				if finished && !state.decided && (state.pending != "" || state.pendingArguments.Len() > 0) {
					if renamer.finishState(state, function) {
						changed = true
					}
				}
				if state.argPairs == nil && state.decided {
					state.argPairs = renamer.renames.argRenamesFor(state.pending)
				}
				if len(state.argPairs) > 0 {
					if arguments, ok := function["arguments"].(string); ok {
						state.argBuffer.WriteString(arguments)
						delete(function, "arguments")
						changed = true
					}
					if finished && state.argBuffer.Len() > 0 {
						function["arguments"] = RemapArgsJSON(state.argBuffer.String(), state.argPairs)
						state.argBuffer.Reset()
						changed = true
					}
				}
			}
		}
		if renamer.renames.HasFilter() {
			choiceCalls := renamer.choiceState(choiceIndex)
			for _, container := range []string{"delta", "message"} {
				message, _ := choice[container].(map[string]any)
				if message == nil {
					continue
				}
				if rawCalls, ok := message["tool_calls"].([]any); ok {
					kept := make([]any, 0, len(rawCalls))
					for callIndex, rawCall := range rawCalls {
						call, _ := rawCall.(map[string]any)
						key := chatCallKey(choiceIndex, call, callIndex)
						state := renamer.tools[key]
						function, _ := call["function"].(map[string]any)
						if state != nil && state.dropped {
							choiceCalls.dropped = true
							changed = true
							continue
						}
						if renamer.renames.ShouldDrop(jsonutil.StringAt(function, "name")) {
							if state != nil {
								state.dropped = true
							}
							choiceCalls.dropped = true
							changed = true
							continue
						}
						choiceCalls.kept = true
						kept = append(kept, rawCall)
					}
					if len(kept) == 0 {
						delete(message, "tool_calls")
					} else {
						message["tool_calls"] = kept
					}
				}
				if function, ok := message["function_call"].(map[string]any); ok {
					if renamer.renames.ShouldDrop(jsonutil.StringAt(function, "name")) {
						choiceCalls.dropped = true
						delete(message, "function_call")
						changed = true
					} else {
						choiceCalls.kept = true
					}
				}
			}
		}
		if finished && finishReason == "tool_calls" {
			choiceCalls := renamer.choiceState(choiceIndex)
			if choiceCalls.dropped && !choiceCalls.kept {
				choice["finish_reason"] = "stop"
				changed = true
			}
		}
		if finished {
			if calls := renamer.pendingCalls(choiceIndex, seen); len(calls) > 0 {
				delta, _ := choice["delta"].(map[string]any)
				if delta == nil {
					delta = map[string]any{}
					choice["delta"] = delta
				}
				existing := jsonutil.SliceAt(delta, "tool_calls")
				delta["tool_calls"] = append(existing, calls...)
				changed = true
			}
		}
	}
	if !changed {
		return []byte(raw)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return []byte(raw)
	}
	return encoded
}

// releasePendingArguments prepends the argument fragments held back while the
// tool name was still ambiguous to the current frame's arguments.
func (renamer *streamToolRenamer) releasePendingArguments(state *streamToolRenameState, function map[string]any) bool {
	if state.pendingArguments.Len() == 0 {
		return false
	}
	arguments := state.pendingArguments.String()
	if current, exists := function["arguments"]; exists {
		fragment, ok := current.(string)
		if !ok {
			return false
		}
		arguments += fragment
	}
	function["arguments"] = arguments
	state.pendingArguments.Reset()
	return true
}

// finishState settles a call the choice finished while its name was still
// ambiguous: the held-back name and arguments are emitted verbatim.
func (renamer *streamToolRenamer) finishState(state *streamToolRenameState, function map[string]any) bool {
	if state.dropped {
		state.decided = true
		return false
	}
	changed := false
	if state.pending != "" {
		function["name"] = state.pending
		changed = true
	}
	if renamer.releasePendingArguments(state, function) {
		changed = true
	}
	state.decided, state.renamed = true, false
	return changed
}

// pendingCalls collects the undecided calls of one choice that the finishing
// frame did not carry, so they are flushed before the choice ends.
func (renamer *streamToolRenamer) pendingCalls(choiceIndex any, skip map[string]bool) []any {
	var calls []any
	for _, key := range renamer.order {
		if skip[key] {
			continue
		}
		state := renamer.tools[key]
		if state == nil || state.dropped || fmt.Sprint(state.choiceIndex) != fmt.Sprint(choiceIndex) {
			continue
		}
		if state.pending == "" && state.pendingArguments.Len() == 0 && state.argBuffer.Len() == 0 {
			continue
		}
		if state.decided && state.pendingArguments.Len() == 0 && state.argBuffer.Len() == 0 {
			continue
		}
		calls = append(calls, renamer.pendingCall(state))
	}
	return calls
}

// pendingCall renders one held-back call as a tool_calls delta and marks it
// decided.
func (renamer *streamToolRenamer) pendingCall(state *streamToolRenameState) any {
	function := map[string]any{}
	arguments := ""
	if state.argBuffer.Len() > 0 {
		arguments = RemapArgsJSON(state.argBuffer.String(), state.argPairs)
		state.argBuffer.Reset()
	} else if state.pendingArguments.Len() > 0 {
		arguments = state.pendingArguments.String()
		state.pendingArguments.Reset()
	}
	if !state.decided && state.pending != "" {
		function["name"] = state.pending
	}
	if arguments != "" {
		function["arguments"] = arguments
	}
	call := map[string]any{"index": state.callIndex, "function": function}
	state.decided, state.renamed = true, false
	state.pendingArguments.Reset()
	return call
}

// finish flushes every call still held back when the stream ends without a
// finish_reason, as one extra Chat frame. It returns nil when nothing is held.
func (renamer *streamToolRenamer) finish() []byte {
	if renamer.protocol != Chat {
		return nil
	}
	type choiceCalls struct {
		index any
		calls []any
	}
	var groups []*choiceCalls
	byIndex := map[string]*choiceCalls{}
	for _, key := range renamer.order {
		state := renamer.tools[key]
		if state == nil || state.dropped {
			continue
		}
		if state.decided && state.pendingArguments.Len() == 0 && state.argBuffer.Len() == 0 {
			continue
		}
		if state.pending == "" && state.pendingArguments.Len() == 0 && state.argBuffer.Len() == 0 {
			continue
		}
		index := state.choiceIndex
		if index == nil {
			index = 0
		}
		indexKey := fmt.Sprint(index)
		group := byIndex[indexKey]
		if group == nil {
			group = &choiceCalls{index: index}
			byIndex[indexKey] = group
			groups = append(groups, group)
		}
		group.calls = append(group.calls, renamer.pendingCall(state))
	}
	if len(groups) == 0 {
		return nil
	}
	choices := make([]any, 0, len(groups))
	for _, group := range groups {
		choices = append(choices, map[string]any{
			"index":         group.index,
			"delta":         map[string]any{"tool_calls": group.calls},
			"finish_reason": nil,
		})
	}
	encoded, err := json.Marshal(map[string]any{"choices": choices})
	if err != nil {
		return nil
	}
	return append(append([]byte("data: "), encoded...), '\n', '\n')
}

// applyNameFragment folds one name fragment into a tool's rename state and
// reports whether the frame changed. Once the accumulated name matches a wire
// name exactly, it is replaced by the client name; while it is still a proper
// prefix of one the name is held back; on divergence the accumulated name is
// written out as is. After a resolved rename, any further fragment is dropped,
// because it belongs to a longer name the client never declared.
func (renamer *streamToolRenamer) applyNameFragment(state *streamToolRenameState, function map[string]any, fragment string) bool {
	if state.dropped {
		return false
	}
	if state.decided {
		if !state.renamed {
			return false
		}
		// A resolved alias accepts no further fragments: any continuation
		// belongs to a longer name the client never declared.
		if _, exists := function["name"]; exists {
			delete(function, "name")
			return true
		}
		return false
	}
	state.pending = mergeToolName(state.pending, fragment)
	if client, ok := renamer.renames.Client(state.pending); ok {
		function["name"] = client
		state.decided, state.renamed = true, true
		return true
	}
	if renamer.renames.HasLongerPrefix(state.pending) || renamer.renames.ManifestHasPrefix(state.pending) {
		// Still a prefix of a known wire name: hold the fragment until a later
		// frame either completes the match or diverges.
		delete(function, "name")
		return true
	}
	// The name is complete. Resolve folds a spelling that differs from exactly
	// one declared client tool only in case or separators; a name nothing
	// declared is written out as the model sent it.
	client, renamed := renamer.renames.Resolve(state.pending)
	function["name"] = client
	state.decided, state.renamed = true, renamed
	if renamer.renames.ShouldDrop(state.pending) {
		state.dropped = true
	}
	return true
}

// toolState returns the rename state for a tool key, creating it on first
// sight.
func (renamer *streamToolRenamer) toolState(key string) *streamToolRenameState {
	if state := renamer.tools[key]; state != nil {
		return state
	}
	state := &streamToolRenameState{}
	renamer.tools[key] = state
	renamer.order = append(renamer.order, key)
	return state
}

// streamUsageTracker is an io.Writer that splits a relayed stream into SSE
// frames and parses them for usage, while recording whether the stream reached
// a terminal or error event and whether any frame failed to parse. It never
// modifies the bytes it is given.
type streamUsageTracker struct {
	parser   *bridgeStreamParser
	forward  func([]byte) error
	buffer   []byte
	usage    Usage
	reported bool
	normal   bool
	error    bool
	parseErr error
}

// streamUsageObserver builds a usage tracker whose parser reads the given
// protocol.
func streamUsageObserver(protocol Protocol) *streamUsageTracker {
	return &streamUsageTracker{parser: &bridgeStreamParser{
		protocol: protocol, tools: map[string]bool{}, toolIDs: map[string]string{}, toolNames: map[string]string{},
		responseArgs: map[string]bool{}, responseReasoning: map[string]bool{},
	}}
}

// Write validates each complete frame before passing its original bytes to
// forward. The bounded tail is retained until a delimiter arrives; errors and
// the terminal event stop copying before any later bytes can be forwarded.
func (observer *streamUsageTracker) Write(data []byte) (int, error) {
	if observer.parseErr != nil {
		return 0, observer.parseErr
	}
	remaining := data
	for len(remaining) > 0 {
		count := min(len(remaining), maxSSEFrameBytes+1-len(observer.buffer))
		observer.buffer = append(observer.buffer, remaining[:count]...)
		remaining = remaining[count:]
		for {
			index, width := nextSSEBoundary(observer.buffer)
			if index < 0 {
				break
			}
			if index+width > maxSSEFrameBytes {
				observer.parseErr = errSSEFrameTooLarge
				break
			}
			observer.consume(observer.buffer[:index+width])
			if observer.parseErr != nil {
				return len(data) - len(remaining), observer.parseErr
			}
			if observer.error {
				return len(data) - len(remaining), errStreamUpstreamFailure
			}
			if observer.forward != nil {
				if err := observer.forward(observer.buffer[:index+width]); err != nil {
					return len(data) - len(remaining), err
				}
			}
			observer.buffer = observer.buffer[index+width:]
			if observer.normal {
				return len(data) - len(remaining), errStreamNormalTermination
			}
		}
		if len(observer.buffer) > maxSSEFrameBytes {
			observer.parseErr = errSSEFrameTooLarge
		}
		if observer.parseErr != nil {
			observer.buffer = nil
			return len(data) - len(remaining), observer.parseErr
		}
	}
	return len(data), nil
}

// Finish returns the merged usage and discards the buffered tail.
func (observer *streamUsageTracker) Finish() Usage {
	// An unterminated final line is not an SSE frame. In particular, do not
	// count a usage object from a response that was cut off at EOF.
	observer.buffer = nil
	return observer.usage
}

func (observer *streamUsageTracker) Reported() bool { return observer.reported }

func (observer *streamUsageTracker) ParseError() error { return observer.parseErr }

// consume parses one complete SSE frame and records its terminal events,
// usage and parse error before Write decides whether the frame can be relayed.
func (observer *streamUsageTracker) consume(frame []byte) {
	err := readSSE(bytes.NewReader(frame), func(eventName, data string) error {
		events, err := observer.parser.Parse(eventName, data)
		if err != nil {
			if observer.parseErr == nil {
				observer.parseErr = err
			}
			return nil
		}
		for _, event := range events {
			switch event.Kind {
			case "done":
				observer.normal = true
			case "error":
				observer.error = true
			}
			if event.Usage != nil {
				observer.reported = true
				mergeBridgeUsage(&observer.usage, *event.Usage)
			}
		}
		return nil
	})
	if err != nil && observer.parseErr == nil {
		observer.parseErr = err
	}
}

// nextSSEBoundary finds the end of the first complete SSE frame in data: it
// returns the index where the frame's terminator starts and the terminator's
// width, preferring whichever of a blank line ("\n\n") or a CRLF blank line
// ("\r\n\r\n") comes first. No complete frame yields -1.
func nextSSEBoundary(data []byte) (int, int) {
	lf := bytes.Index(data, []byte("\n\n"))
	crlf := bytes.Index(data, []byte("\r\n\r\n"))
	if lf < 0 {
		if crlf < 0 {
			return -1, 0
		}
		return crlf, 4
	}
	if crlf >= 0 && crlf < lf {
		return crlf, 4
	}
	return lf, 2
}

// readSSE reads a stream and calls handler once per complete SSE record, with
// the record's event name and its data lines joined by newlines. A record ends
// at a blank line; comment lines are skipped, and a record without any data
// line is not delivered. A final record whose data is not terminated by a
// blank line is an unexpected EOF rather than a complete event. Scanner
// errors, and errors returned by handler, end the read.
func readSSE(reader io.Reader, handler func(eventName, data string) error) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), maxSSEFrameBytes)
	var eventName string
	var dataLines []string
	frameBytes := 0
	flush := func() error {
		if len(dataLines) == 0 {
			eventName = ""
			return nil
		}
		err := handler(eventName, strings.Join(dataLines, "\n"))
		eventName = ""
		dataLines = dataLines[:0]
		return err
	}
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		frameBytes += len(line) + 1
		if frameBytes > maxSSEFrameBytes {
			return errSSEFrameTooLarge
		}
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			frameBytes = 0
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if len(dataLines) > 0 {
		// A blank line is the SSE record delimiter. Do not parse a final
		// unterminated record as a complete frame; an EOF without a terminal
		// event is handled by the caller as a truncated stream.
		return errSSEUnexpectedEOF
	}
	return nil
}
